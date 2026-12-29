package server

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// Java's BqLoadOperatorFactory and BqExtractOperatorFactory pass these
// values to the BigQuery client without validating the URI syntax. Digdag
// accepts only lowercase GCS buckets and object names without control
// characters, so a bad path fails before any job is submitted.
var bqGCSURI = regexp.MustCompile(`^gs://([a-z0-9][a-z0-9._-]{1,220}[a-z0-9])/([^\x00-\x1f\x7f]+)$`)

type bqField struct{ key, field string }

// bqTransfer returns the inner JobConfigurationLoad or JobConfigurationExtract
// that Java builds for bq_load> or bq_extract>. The caller adds the
// JobConfiguration wrapper and the jobReference.
func bqTransfer(op string, all *config.Object, project string) (map[string]any, error) {
	if op != "bq_load" && op != "bq_extract" {
		return nil, errors.New("bq> unsupported transfer operator")
	}
	if err := checkBQOptions(all); err != nil {
		return nil, fmt.Errorf("%s> %w", op, err)
	}
	var cfg map[string]any
	var err error
	if op == "bq_load" {
		cfg, err = bqLoadJob(all, project)
	} else {
		cfg, err = bqExtractJob(all, project)
	}
	if err != nil {
		return nil, fmt.Errorf("%s> %w", op, err)
	}
	return cfg, nil
}

func bqLoadJob(all *config.Object, project string) (map[string]any, error) {
	sources, err := bqOptURIs(all.Get("_command"), "_command")
	if err != nil {
		return nil, err
	}
	cfg := map[string]any{"sourceUris": sources}
	if value := all.Get("schema"); value != nil {
		// The owner loads inline or file schemas into a mapping before this call.
		schema, ok := value.(*config.Object)
		if !ok || !bqSchemaValid(schema) {
			return nil, errors.New("invalid schema")
		}
		cfg["schema"] = schema
	}
	defaultProject, defaultDataset, err := bqOptDataset(all, project)
	if err != nil {
		return nil, err
	}
	destination, ok, err := bqOptString(all, "destination_table")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("destination_table is required")
	}
	table, err := bqTableRef(destination, defaultProject, defaultDataset)
	if err != nil {
		return nil, err
	}
	cfg["destinationTable"] = table

	if err := bqCopyStrings(all, cfg, []bqField{
		{"create_disposition", "createDisposition"}, {"write_disposition", "writeDisposition"},
		{"source_format", "sourceFormat"}, {"field_delimiter", "fieldDelimiter"},
		{"encoding", "encoding"}, {"quote", "quote"},
	}); err != nil {
		return nil, err
	}
	if err := bqCopyInts(all, cfg, []bqField{{"skip_leading_rows", "skipLeadingRows"}, {"max_bad_records", "maxBadRecords"}}); err != nil {
		return nil, err
	}
	if err := bqCopyBools(all, cfg, []bqField{
		{"allow_quoted_newlines", "allowQuotedNewlines"}, {"allow_jagged_rows", "allowJaggedRows"},
		{"ignore_unknown_values", "ignoreUnknownValues"}, {"autodetect", "autodetect"},
	}); err != nil {
		return nil, err
	}
	// Java's getListOrEmpty sends both fields even when omitted.
	for _, list := range []bqField{{"projection_fields", "projectionFields"}, {"schema_update_options", "schemaUpdateOptions"}} {
		values, err := bqOptStrings(all, list.key)
		if err != nil {
			return nil, err
		}
		cfg[list.field] = values
	}
	return cfg, nil
}

func bqExtractJob(all *config.Object, project string) (map[string]any, error) {
	destination := all.Get("destination")
	destinations, err := bqOptURIs(destination, "destination")
	if err != nil {
		return nil, err
	}
	defaultProject, defaultDataset, err := bqOptDataset(all, project)
	if err != nil {
		return nil, err
	}
	command, ok, err := bqOptString(all, "_command")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("_command is required")
	}
	source, err := bqTableRef(command, defaultProject, defaultDataset)
	if err != nil {
		return nil, err
	}
	// BqExtractOperatorFactory distinguishes a scalar from a one-item list.
	cfg := map[string]any{"sourceTable": source}
	if _, scalar := destination.(string); scalar {
		cfg["destinationUri"] = destinations[0]
	} else {
		cfg["destinationUris"] = destinations
	}
	if err := bqCopyBools(all, cfg, []bqField{{"print_header", "printHeader"}}); err != nil {
		return nil, err
	}
	if err := bqCopyStrings(all, cfg, []bqField{
		{"field_delimiter", "fieldDelimiter"}, {"destination_format", "destinationFormat"}, {"compression", "compression"},
	}); err != nil {
		return nil, err
	}
	return cfg, nil
}

// bqOptDataset mirrors Bq.datasetReference: a project in the dataset option
// becomes the default project for the table reference. Otherwise the job
// project applies.
func bqOptDataset(all *config.Object, project string) (string, string, error) {
	text, ok, err := bqOptString(all, "dataset")
	if err != nil || !ok {
		return project, "", err
	}
	parts := bqDataset.FindStringSubmatch(text)
	if parts == nil {
		return "", "", errors.New("invalid dataset")
	}
	if parts[1] != "" {
		return parts[1], parts[2], nil
	}
	return project, parts[2], nil
}

// bqTableRef mirrors Bq.tableReference. Each component omitted from the table
// reference comes from the default project and dataset.
func bqTableRef(text, project, dataset string) (map[string]string, error) {
	parts := bqTable.FindStringSubmatch(text)
	if parts == nil || len(parts[3]) > 1024 {
		return nil, errors.New("invalid table reference")
	}
	if parts[1] != "" {
		project = parts[1]
	}
	if parts[2] != "" {
		dataset = parts[2]
	}
	if dataset == "" {
		return nil, errors.New("table reference requires a dataset")
	}
	return map[string]string{"projectId": project, "datasetId": dataset, "tableId": parts[3] + parts[4]}, nil
}

// bqOptURIs accepts one URI or a non-empty list. Java tries the list form
// first and falls back to a scalar.
func bqOptURIs(value any, key string) ([]string, error) {
	var uris []string
	switch v := value.(type) {
	case nil:
		return nil, fmt.Errorf("%s is required", key)
	case string:
		uris = []string{v}
	case []any:
		if len(v) == 0 {
			return nil, fmt.Errorf("%s must not be empty", key)
		}
		uris = make([]string, 0, len(v))
		for _, item := range v {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("invalid %s", key)
			}
			uris = append(uris, text)
		}
	default:
		return nil, fmt.Errorf("invalid %s", key)
	}
	for _, uri := range uris {
		if !bqValidGCS(uri) {
			return nil, fmt.Errorf("invalid %s gs:// URI", key)
		}
	}
	return uris, nil
}

func bqValidGCS(uri string) bool {
	parts := bqGCSURI.FindStringSubmatch(uri)
	if parts == nil || len(parts[2]) > 1024 {
		return false
	}
	for segment := range strings.SplitSeq(parts[2], "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// bqSchemaValid checks the shape of a TableSchema that Java maps with Jackson.
// Other properties pass through unchanged, because BigQuery supports more than
// the fields that this check reads.
func bqSchemaValid(schema *config.Object) bool {
	fields, ok := schema.Get("fields").([]any)
	return ok && bqSchemaFieldsValid(fields)
}

func bqSchemaFieldsValid(fields []any) bool {
	for _, item := range fields {
		field, ok := item.(*config.Object)
		if !ok {
			return false
		}
		for _, key := range []string{"name", "type"} {
			if text, ok := field.Get(key).(string); !ok || text == "" {
				return false
			}
		}
		for _, key := range []string{"mode", "description"} {
			if value := field.Get(key); value != nil {
				if _, ok := value.(string); !ok {
					return false
				}
			}
		}
		if value := field.Get("fields"); value != nil {
			nested, ok := value.([]any)
			if !ok || !bqSchemaFieldsValid(nested) {
				return false
			}
		}
	}
	return true
}

func bqOptString(all *config.Object, key string) (string, bool, error) {
	value := all.Get(key)
	if value == nil {
		return "", false, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", false, fmt.Errorf("invalid %s", key)
	}
	return text, true, nil
}

func bqOptStrings(all *config.Object, key string) ([]string, error) {
	value := all.Get(key)
	if value == nil {
		return []string{}, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("invalid %s", key)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("invalid %s", key)
		}
		out = append(out, text)
	}
	return out, nil
}

func bqCopyStrings(all *config.Object, out map[string]any, fields []bqField) error {
	for _, f := range fields {
		text, ok, err := bqOptString(all, f.key)
		if err != nil {
			return err
		}
		if ok {
			out[f.field] = text
		}
	}
	return nil
}

// Jackson coerces a numeric string to int. A JSON float is rejected rather
// than truncated. The value must fit in Java's int.
func bqCopyInts(all *config.Object, out map[string]any, fields []bqField) error {
	for _, f := range fields {
		value := all.Get(f.key)
		if value == nil {
			continue
		}
		var n int64
		switch v := value.(type) {
		case int64:
			n = v
		case string:
			parsed, err := strconv.ParseInt(v, 10, 32)
			if err != nil {
				return fmt.Errorf("invalid %s", f.key)
			}
			n = parsed
		default:
			return fmt.Errorf("invalid %s", f.key)
		}
		if n < math.MinInt32 || n > math.MaxInt32 {
			return fmt.Errorf("invalid %s", f.key)
		}
		out[f.field] = n
	}
	return nil
}

// config.Boolean matches Jackson's coercion for the Java boolean options.
func bqCopyBools(all *config.Object, out map[string]any, fields []bqField) error {
	for _, f := range fields {
		value := all.Get(f.key)
		if value == nil {
			continue
		}
		flag, err := config.Boolean(value)
		if err != nil {
			return fmt.Errorf("invalid %s", f.key)
		}
		out[f.field] = flag
	}
	return nil
}
