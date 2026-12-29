package run

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"golang.org/x/sys/unix"
)

var errPGRows = errors.New("pg> cannot read the query result")

func pgColumns(rows *sql.Rows) ([]*sql.ColumnType, []any, error) {
	cols, err := rows.ColumnTypes()
	if err != nil || len(cols) == 0 {
		return nil, nil, errors.New("pg> expected a single read-only query with columns")
	}
	dest := make([]any, len(cols))
	for i := range dest {
		dest[i] = new(any)
	}
	return cols, dest, nil
}

// Java builds a HashMap for each row. Its bucket order is observable in
// JSON.stringify and in iteration. Compute it once, not for every row.
func pgColumnOrder(cols []*sql.ColumnType) []int {
	size := 16
	for len(cols) > size*3/4 {
		size *= 2
	}
	order := make([]int, len(cols))
	buckets := make([]int, len(cols))
	for i, col := range cols {
		var h uint32
		for _, r := range col.Name() {
			if r > 0xffff {
				var hi rune
				hi, r = utf16.EncodeRune(r)
				h = h*31 + uint32(hi)
			}
			h = h*31 + uint32(r)
		}
		order[i] = i
		buckets[i] = int(h^(h>>16)) & (size - 1)
	}
	slices.SortStableFunc(order, func(i, j int) int { return buckets[i] - buckets[j] })
	return order
}

func pgStore(rows *sql.Rows, limits config.PGLimits, all bool) (*config.Object, error) {
	cols, dest, err := pgColumns(rows)
	if err != nil {
		return nil, err
	}
	if int64(len(cols)) > limits.Columns {
		return nil, fmt.Errorf("pg> number of result columns exceeded the limit: %d > %d", len(cols), limits.Columns)
	}
	order := pgColumnOrder(cols)
	var first *config.Object
	list := []any{}
	for rows.Next() {
		if first != nil {
			continue // first still drains the statement, including late errors
		}
		if all && int64(len(list)) >= limits.Rows {
			return nil, fmt.Errorf("pg> number of result rows exceeded the limit: %d > %d", len(list)+1, limits.Rows)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, errPGRows
		}
		row := &config.Object{}
		for _, i := range order {
			v, err := pgValue(cols[i].DatabaseTypeName(), *dest[i].(*any), false)
			if err != nil {
				return nil, err
			}
			if s, ok := v.(string); ok && int64(len(s)) > limits.ValueSize {
				if n, _ := utf16Length(s); int64(n) > limits.ValueSize {
					return nil, fmt.Errorf("pg> size of result value exceeded the limit: %d > %d", n, limits.ValueSize)
				}
			}
			row.Set(cols[i].Name(), v)
		}
		if all {
			list = append(list, row)
		} else {
			first = row
		}
	}
	if rows.Err() != nil {
		return nil, errPGRows
	}
	store, pg := &config.Object{}, &config.Object{}
	store.Set("pg", pg)
	if all {
		pg.Set("last_results", list)
	} else {
		if first == nil {
			first = &config.Object{}
		}
		pg.Set("last_results", first)
	}
	return store, nil
}

func pgValue(kind string, raw any, csv bool) (any, error) {
	switch v := raw.(type) {
	case nil, bool, int64, string:
		return v, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			break
		}
		if csv {
			return config.JSON(v) // Java float spelling, including .0 and exponents
		}
		return v, nil
	case []byte:
		switch kind {
		case "NUMERIC":
			s := string(v)
			if csv {
				// BigDecimal switches to scientific notation below 1e-6,
				// retaining the scale of the significant digits.
				abs := strings.TrimPrefix(s, "-")
				if frac, ok := strings.CutPrefix(abs, "0."); ok && len(frac) > 6 {
					digits := strings.TrimLeft(frac, "0")
					if digits == "" {
						return "0E-" + strconv.Itoa(len(frac)), nil
					}
					if exponent := len(frac) - len(digits) + 1; exponent > 6 {
						if len(digits) > 1 {
							digits = digits[:1] + "." + digits[1:]
						}
						return s[:len(s)-len(abs)] + digits + "E-" + strconv.Itoa(exponent), nil
					}
				}
				return s, nil
			}
			// PostgreSQL sends NUMERIC as decimal text. Keep scale-zero
			// values exact until an expression actually asks JS to use one.
			if !strings.Contains(s, ".") {
				if n, err := strconv.ParseInt(s, 10, 64); err == nil {
					return n, nil
				} else if errors.Is(err, strconv.ErrRange) {
					return json.Number(s), nil // Same representation as config.DecodeJSON on replay.
				}
			}
			if n, err := strconv.ParseFloat(s, 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
				return n, nil
			}
		case "BPCHAR", "NAME", "UUID", "UNKNOWN":
			return string(v), nil
		}
	case time.Time:
		if kind == "TIME" {
			return v.Format("15:04:05"), nil
		}
		if !csv {
			return v.UnixMilli(), nil
		}
		if kind == "DATE" {
			return v.Format("2006-01-02"), nil
		}
		s := v.Format("2006-01-02 15:04:05.999999999")
		if v.Nanosecond() == 0 {
			s += ".0"
		}
		return s, nil
	}
	return nil, errors.New("pg> unsupported result value; cast the column to text in SQL")
}

// Keep the directory descriptor pinned across the entire download. Go 1.24
// os.Root has no Rename; use renameat so a symlink swap can't redirect it.
func pgDownload(ctx context.Context, project, path string, rows *sql.Rows) error {
	dir, err := os.OpenInRoot(project, filepath.Dir(path))
	if err != nil {
		return errors.New("pg> invalid download_file directory")
	}
	defer dir.Close()
	fd, name := int(dir.Fd()), filepath.Base(path)
	var st unix.Stat_t
	err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil && err != unix.ENOENT || err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("pg> download_file must name a regular file")
	}
	tmp := ".digdag-pg-" + rand.Text()
	out, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return errors.New("pg> cannot create download_file")
	}
	file := os.NewFile(uintptr(out), tmp)
	w := bufio.NewWriter(file)
	err = pgCSV(w, rows)
	if err == nil {
		err = w.Flush()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = unix.Renameat(fd, tmp, fd, name)
	}
	if err != nil {
		unix.Unlinkat(fd, tmp, 0)
	}
	return err
}

var pgEscape = strings.NewReplacer(`"`, `""`, "\r\n", "\n", "\r", "\n")

// JDBC distinguishes SQL NULL (an absent field) from an empty string ("").
func pgCSV(w *bufio.Writer, rows *sql.Rows) error {
	cols, dest, err := pgColumns(rows)
	if err != nil {
		return err
	}
	field := func(i int, v any) {
		if i != 0 {
			w.WriteByte(',')
		}
		if v == nil {
			return
		}
		s, ok := v.(string)
		if !ok {
			s = fmt.Sprint(v)
		}
		if s == "" || strings.ContainsAny(s, ",\"\r\n") {
			w.WriteByte('"')
			pgEscape.WriteString(w, s)
			w.WriteByte('"')
		} else {
			w.WriteString(s)
		}
	}
	for i, col := range cols {
		field(i, col.Name())
	}
	w.WriteString("\r\n")
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return errPGRows
		}
		for i, col := range cols {
			value, err := pgValue(col.DatabaseTypeName(), *dest[i].(*any), true)
			if err != nil {
				return err
			}
			field(i, value)
		}
		if _, err := w.WriteString("\r\n"); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return errPGRows
	}
	return nil
}
