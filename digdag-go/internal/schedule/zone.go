package schedule

import (
	"archive/zip"
	"bytes"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
)

// Copied from the Go toolchain so region rules do not depend on the host.
//
//go:embed zoneinfo.zip
var zoneinfoZip []byte

// Java ZoneId names missing from that zip, or stored there as city links.
// TZif files compiled from tzjava/*.zi to match JDK 15 offsets.
//
//go:embed tzjava/SystemV tzjava/EST5EDT tzjava/CST6CDT tzjava/MST7MDT tzjava/PST8PDT
var tzjava embed.FS

// Host and zip leftovers that Java's ZoneId.of rejects. GMT+0 and GMT-0 are
// offsets, handled before a region lookup.
var rejectRegion = map[string]bool{
	"EST": true, "MST": true, "HST": true, "ROC": true, "Factory": true,
	"GMT+0": true, "GMT-0": true,
}

var (
	zoneOnce sync.Once
	zoneData map[string][]byte
	zoneErr  error
)

func loadRegion(name string) (*time.Location, error) {
	zoneOnce.Do(readZoneinfo)
	if zoneErr != nil {
		return nil, zoneErr
	}
	if name == "UTC" {
		return time.UTC, nil
	}
	if rejectRegion[name] {
		return nil, fmt.Errorf("unknown time zone %s", name)
	}
	data, ok := zoneData[name]
	if !ok {
		return nil, fmt.Errorf("unknown time zone %s", name)
	}
	return time.LoadLocationFromTZData(name, data)
}

func readZoneinfo() {
	r, err := zip.NewReader(bytes.NewReader(zoneinfoZip), int64(len(zoneinfoZip)))
	if err != nil {
		zoneErr = err
		return
	}
	zoneData = make(map[string][]byte, len(r.File))
	for _, f := range r.File {
		if f.FileInfo().IsDir() || rejectRegion[f.Name] {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			zoneErr = err
			return
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			zoneErr = err
			return
		}
		zoneData[f.Name] = data
	}
	err = fs.WalkDir(tzjava, "tzjava", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := tzjava.ReadFile(path)
		if err != nil {
			return err
		}
		zoneData[strings.TrimPrefix(path, "tzjava/")] = data
		return nil
	})
	if err != nil {
		zoneErr = err
	}
}
