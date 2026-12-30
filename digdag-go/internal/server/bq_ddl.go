package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

var (
	bqDDLID         = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	bqDDLColumn     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,299}$`)
	bqDDLLabelKey   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	bqDDLLabelValue = regexp.MustCompile(`^[a-z0-9_-]{0,63}$`)
	bqDDLDigits     = regexp.MustCompile(`^[0-9]+$`)
)

func bqDDLValidID(s string) bool {
	return len(s) <= 1024 && bqDDLID.MatchString(s)
}

type bqDDLOp struct {
	dataset, table string
	drop           bool
	create         []byte
}

// The compatibility scanner checks expressions separately. Only runtime
// knows the authorized project, so enforce project equality there.
func checkBQDDL(all *config.Object) error {
	_, err := bqDDLPlan(all, "")
	return err
}

var bqDDLGroups = []struct {
	key                 string
	table, drop, create bool
}{
	{"delete_datasets", false, true, false},
	{"empty_datasets", false, true, true},
	{"create_datasets", false, false, true},
	{"delete_tables", true, true, false},
	{"empty_tables", true, true, true},
	{"create_tables", true, false, true},
}

func bqDDLKeys(o *config.Object, keys ...string) error {
	for _, f := range o.Fields {
		if !slices.Contains(keys, f.Key) {
			return errors.New("unsupported DDL metadata")
		}
	}
	return nil
}

func bqDDLProject(project, ref string) bool {
	return bqProject.MatchString(ref) && (project == "" || project == ref)
}

// BqDdlOperatorFactory collects these six groups in this order. Prepare the
// entire batch, including insert bodies, before the first destructive step.
func bqDDLPlan(all *config.Object, project string) ([]bqDDLOp, error) {
	if err := checkBQOptions(all); err != nil {
		return nil, err
	}
	if all.Get("access") != nil {
		return nil, errors.New("unsupported access")
	}
	static := project == ""
	var dataset string
	if all.Get("dataset") != nil {
		p, ds, err := bqOptDataset(all, project)
		if err != nil || p != "" && !bqDDLProject(project, p) || !bqDDLValidID(ds) {
			return nil, errors.New("invalid or cross-project dataset")
		}
		dataset = ds
	}
	var ops []bqDDLOp
	var declared bool
	for _, group := range bqDDLGroups {
		v := all.Get(group.key)
		if v == nil {
			continue
		}
		declared = true
		items, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("%s must be a list", group.key)
		}
		for _, item := range items {
			o, object := item.(*config.Object)
			if object {
				if !group.create {
					return nil, fmt.Errorf("%s requires string references", group.key)
				}
				var err error
				if group.table {
					err = bqDDLKeys(o, "id", "project", "dataset", "friendly_name", "expiration_time", "schema", "time_partitioning")
				} else {
					err = bqDDLKeys(o, "id", "project", "friendly_name", "default_table_expiration", "location", "labels")
				}
				if err != nil {
					return nil, err
				}
			}
			op := bqDDLOp{drop: group.drop}
			var ref string
			switch v := item.(type) {
			case string:
				if group.table {
					parts := bqTable.FindStringSubmatch(v)
					if parts == nil || parts[4] != "" {
						return nil, errors.New("invalid or decorated table reference")
					}
					ref, op.dataset, op.table = parts[1], parts[2], parts[3]
				} else {
					parts := bqDataset.FindStringSubmatch(v)
					if parts == nil {
						return nil, errors.New("invalid dataset reference")
					}
					ref, op.dataset = parts[1], parts[2]
				}
			case *config.Object:
				if v.Has("project") {
					ref, _ = v.Get("project").(string)
					if ref == "" {
						return nil, errors.New("invalid project")
					}
				}
				id, _ := v.Get("id").(string)
				if group.table {
					op.table = id
					if v.Has("dataset") {
						op.dataset, _ = v.Get("dataset").(string)
						if op.dataset == "" {
							return nil, errors.New("invalid dataset")
						}
					}
				} else {
					op.dataset = id
				}
			default:
				return nil, fmt.Errorf("invalid entry in %s", group.key)
			}
			if group.table && op.dataset == "" {
				op.dataset = dataset
			}
			if ref != "" && !bqDDLProject(project, ref) || group.table && !bqDDLValidID(op.table) || !bqDDLValidID(op.dataset) {
				return nil, fmt.Errorf("invalid or cross-project reference in %s", group.key)
			}
			if group.create {
				body := make(map[string]any)
				if object {
					if err := bqDDLMetadata(o, body, group.table); err != nil {
						return nil, err
					}
				}
				if !static {
					if group.table {
						body["tableReference"] = map[string]string{"projectId": project, "datasetId": op.dataset, "tableId": op.table}
					} else {
						body["datasetReference"] = map[string]string{"projectId": project, "datasetId": op.dataset}
					}
					var err error
					op.create, err = json.Marshal(body)
					if err != nil {
						return nil, errors.New("invalid DDL metadata")
					}
				}
			}
			if !static {
				ops = append(ops, op)
			}
		}
	}
	if !declared {
		return nil, errors.New("bq_ddl requires a named dataset or table action")
	}
	return ops, nil
}

func bqDDLMetadata(o *config.Object, body map[string]any, table bool) error {
	if s, ok, err := bqOptString(o, "friendly_name"); err != nil || len(s) > 1024 {
		return errors.New("invalid friendly_name")
	} else if ok {
		body["friendlyName"] = s
	}
	if !table {
		if v := o.Get("default_table_expiration"); v != nil {
			s, _ := v.(string)
			ms, err := schedule.ParseDurationMillis("default_table_expiration", s)
			if err != nil || ms < 3600000 {
				return errors.New("invalid default_table_expiration")
			}
			body["defaultTableExpirationMs"] = strconv.FormatInt(ms, 10)
		}
		if s, ok, err := bqOptString(o, "location"); err != nil || ok && !bqLocation.MatchString(s) {
			return errors.New("invalid location")
		} else if ok {
			body["location"] = s
		}
		if labels, err := o.Nested("labels"); err != nil || labels != nil && len(labels.Fields) > 64 {
			return errors.New("invalid labels")
		} else if labels != nil {
			for _, f := range labels.Fields {
				s, ok := f.Value.(string)
				if !ok || !bqDDLLabelKey.MatchString(f.Key) || !bqDDLLabelValue.MatchString(s) {
					return errors.New("invalid labels")
				}
			}
			body["labels"] = labels
		}
		return nil
	}
	if v := o.Get("expiration_time"); v != nil {
		// TimestampParam accepts epoch seconds or a local-or-instant ISO
		// timestamp. This executor has no workflow zone; never guess one.
		s, _ := v.(string)
		if n, ok := v.(int64); ok {
			s = strconv.FormatInt(n, 10)
		}
		var ms int64
		if bqDDLDigits.MatchString(s) {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n > 253402300799 {
				return errors.New("invalid expiration_time")
			}
			ms = n * 1000
		} else {
			t, err := schedule.ParseISOTime(s, schedule.WorkflowTime)
			if err != nil || t.Local {
				return errors.New("expiration_time requires epoch seconds or an explicit offset")
			}
			ms = t.Clock.UnixMilli()
		}
		body["expirationTime"] = strconv.FormatInt(ms, 10)
	}
	schema, err := o.Nested("schema")
	if err != nil || schema != nil && (len(schema.Fields) != 1 || !bqSchemaValid(schema) || !bqDDLFields(schema.Get("fields").([]any), 1)) {
		return errors.New("invalid schema")
	}
	if schema != nil {
		body["schema"] = schema
	}
	partition, err := o.Nested("time_partitioning")
	if err != nil {
		return errors.New("invalid time_partitioning")
	}
	if partition != nil {
		if err := bqDDLKeys(partition, "type", "field", "expirationMs", "requirePartitionFilter"); err != nil {
			return err
		}
		typ, _ := partition.Get("type").(string)
		switch typ {
		case "HOUR", "DAY", "MONTH", "YEAR":
		default:
			return errors.New("invalid partition type")
		}
		p := map[string]any{"type": typ}
		if partition.Has("field") {
			name, _ := partition.Get("field").(string)
			if schema == nil || !bqDDLPartitionColumn(schema, name, typ) {
				return errors.New("invalid partition field")
			}
			p["field"] = name
		}
		if v := partition.Get("expirationMs"); v != nil {
			s, _ := v.(string)
			if n, ok := v.(int64); ok {
				s = strconv.FormatInt(n, 10)
			}
			ms, err := strconv.ParseInt(s, 10, 64)
			if err != nil || ms <= 0 {
				return errors.New("invalid partition expirationMs")
			}
			p["expirationMs"] = strconv.FormatInt(ms, 10)
		}
		if v := partition.Get("requirePartitionFilter"); v != nil {
			b, err := config.Boolean(v)
			if err != nil {
				return errors.New("invalid requirePartitionFilter")
			}
			p["requirePartitionFilter"] = b
		}
		body["timePartitioning"] = p
	}
	return nil
}

// Only called after the shared TableSchema shape check. DDL additionally
// validates field definitions before dropping a table to re-create it.
func bqDDLFields(fields []any, depth int) bool {
	if len(fields) == 0 || depth > 15 {
		return false
	}
	seen := make(map[string]bool, len(fields))
	for _, v := range fields {
		f := v.(*config.Object)
		name := strings.ToLower(f.Get("name").(string))
		if !bqDDLColumn.MatchString(name) || seen[name] || bqDDLKeys(f, "name", "type", "mode", "description", "fields") != nil {
			return false
		}
		seen[name] = true
		if mode, ok, _ := bqOptString(f, "mode"); ok && !slices.Contains([]string{"NULLABLE", "REQUIRED", "REPEATED"}, mode) {
			return false
		}
		switch strings.ToUpper(f.Get("type").(string)) {
		case "RECORD", "STRUCT":
			nested, _ := f.Get("fields").([]any)
			if !bqDDLFields(nested, depth+1) {
				return false
			}
		case "STRING", "BYTES", "INTEGER", "INT64", "FLOAT", "FLOAT64", "BOOLEAN", "BOOL", "TIMESTAMP", "DATE", "TIME", "DATETIME", "GEOGRAPHY", "NUMERIC", "BIGNUMERIC", "JSON":
			if f.Has("fields") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func bqDDLPartitionColumn(schema *config.Object, name, typ string) bool {
	for _, v := range schema.Get("fields").([]any) {
		f := v.(*config.Object)
		if f.Get("name") == name && f.Get("mode") != "REPEATED" {
			s := strings.ToUpper(f.Get("type").(string))
			return s == "TIMESTAMP" || s == "DATETIME" || s == "DATE" && typ != "HOUR"
		}
	}
	return false
}

type bqDDLRun struct {
	ctx               context.Context
	auth              *googleAuth
	client            http.Client
	project, datasets string
	changed           bool
}

func bqDDL(ctx context.Context, auth *googleAuth, endpoint, project string, all *config.Object) error {
	if auth == nil || !auth.ddl || auth.scope != bqScope || endpoint != "https://"+auth.host || !bqProject.MatchString(project) {
		return errors.New("bq_ddl> unauthorized destination")
	}
	ops, err := bqDDLPlan(all, project)
	if err != nil {
		return fmt.Errorf("bq_ddl> %w", err)
	}
	r := bqDDLRun{ctx: ctx, auth: auth, client: *auth.client, project: project, datasets: endpoint + "/bigquery/v2/projects/" + project + "/datasets"}
	r.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// DELETE has no body to prevent transport-level replay. Never put a
	// mutation on a reused connection or an HTTP/2 retryable stream.
	if tr, ok := r.client.Transport.(*http.Transport); ok {
		t := tr.Clone()
		t.DisableKeepAlives = true
		t.Protocols = new(http.Protocols)
		t.Protocols.SetHTTP1(true)
		r.client.Transport = t
	}
	for _, op := range ops {
		if err := r.perform(op); err != nil {
			if r.changed {
				return run.ErrUnknown
			}
			return err
		}
	}
	return nil
}

func (r *bqDDLRun) perform(op bqDDLOp) error {
	collection := r.datasets
	if op.table != "" {
		collection += "/" + op.dataset + "/tables"
	}
	if op.drop {
		if op.table == "" {
			if err := r.dropDataset(op.dataset); err != nil {
				return err
			}
		} else if _, err := r.request(http.MethodDelete, collection+"/"+op.table, nil); err != nil {
			return err
		}
	}
	if op.create != nil {
		receipt, err := r.request(http.MethodPost, collection, op.create)
		if err != nil || receipt == nil { // 409: BqClient treats an existing object as success.
			return err
		}
		if !r.matches(receipt, op.dataset, op.table) {
			return run.ErrUnknown
		}
	}
	return nil
}

func (r *bqDDLRun) matches(obj *config.Object, dataset, table string) bool {
	key := "datasetReference"
	if table != "" {
		key = "tableReference"
	}
	ref, _ := obj.Get(key).(*config.Object)
	return ref != nil && ref.Get("projectId") == r.project && ref.Get("datasetId") == dataset && (table == "" || ref.Get("tableId") == table)
}

// BqClient deletes listed tables, not everything deleteContents=true might
// remove. Validate the entire listing before deleting, including later pages.
func (r *bqDDLRun) dropDataset(dataset string) error {
	path := r.datasets + "/" + dataset
	obj, err := r.request(http.MethodGet, path, nil)
	if err != nil || obj == nil { // absent
		return err
	}
	invalid := errors.New("bq_ddl> invalid dataset or table listing")
	if !r.matches(obj, dataset, "") {
		return invalid
	}
	var ids []string
	seen := make(map[string]bool)
	pages := make(map[string]bool)
	for query := ""; ; {
		list, err := r.request(http.MethodGet, path+"/tables"+query, nil)
		if err != nil {
			return err
		}
		if list == nil {
			return invalid
		}
		tables, ok := list.Get("tables").([]any)
		if !ok && list.Get("tables") != nil || len(ids)+len(tables) > 100000 {
			return invalid
		}
		for _, v := range tables {
			table, ok := v.(*config.Object)
			if !ok {
				return invalid
			}
			ref, _ := table.Nested("tableReference")
			if ref == nil {
				return invalid
			}
			id, _ := ref.Get("tableId").(string)
			if !bqDDLValidID(id) || seen[id] || !r.matches(table, dataset, id) {
				return invalid
			}
			seen[id] = true
			ids = append(ids, id)
		}
		token, _, err := bqOptString(list, "nextPageToken")
		if err != nil || len(token) > 4096 || pages[token] || len(pages) >= 1000 {
			return invalid
		}
		if token == "" {
			break
		}
		pages[token] = true
		query = "?pageToken=" + url.QueryEscape(token)
	}
	for _, id := range ids {
		if _, err := r.request(http.MethodDelete, path+"/tables/"+id, nil); err != nil {
			return err
		}
	}
	_, err = r.request(http.MethodDelete, path, nil)
	return err
}

func (r *bqDDLRun) request(method, target string, body []byte) (*config.Object, error) {
	req, err := http.NewRequestWithContext(r.ctx, method, target, bytes.NewReader(body))
	if err != nil || r.auth.authorize(req) != nil {
		return nil, errors.New("bq_ddl> authorization failed")
	}
	req.GetBody = nil
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if method != http.MethodGet {
			return nil, run.ErrUnknown
		}
		return nil, errors.New("bq_ddl> read failed")
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	if method == http.MethodPost && code == 409 || method != http.MethodPost && code == 404 {
		return nil, nil
	}
	if method == http.MethodDelete && code == 204 {
		r.changed = true
		return nil, nil
	}
	if code != 200 && !(method == http.MethodPost && code == 201) {
		if method != http.MethodGet && !(code >= 400 && code < 500 && code != 408 && code != 409 && code != 429) {
			return nil, run.ErrUnknown
		}
		return nil, fmt.Errorf("bq_ddl> request rejected: HTTP %d", code)
	}
	if method != http.MethodGet {
		r.changed = true
	}
	if method == http.MethodDelete && resp.ContentLength == 0 {
		return nil, nil
	}
	limited := &io.LimitedReader{R: resp.Body, N: (4 << 20) + 1}
	v, err := config.DecodeJSON(limited)
	obj, ok := v.(*config.Object)
	if err != nil || !ok || limited.N == 0 || obj.Has("error") || method == http.MethodDelete && len(obj.Fields) != 0 {
		return nil, errors.New("bq_ddl> invalid response")
	}
	return obj, nil
}
