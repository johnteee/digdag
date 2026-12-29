package server

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

var (
	bqDataset  = regexp.MustCompile(`^(?:([^:]+):)?([^.]+)$`)
	bqTable    = regexp.MustCompile(`^(?:([^:]+):)?(?:([^.]+)\.)?([a-zA-Z0-9_]+)(\$[0-9]{8})?$`)
	bqLocation = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

func checkBQOptions(all *config.Object) error {
	// Never accept an alternative authority or silently discard a cost cap.
	for _, key := range []string{"endpoint", "credential", "credentials", "token_uri", "access_token", "job_id", "maximum_bytes_billed", "dry_run"} {
		if all.Get(key) != nil {
			return fmt.Errorf("unsupported %s", key)
		}
	}
	return nil
}

// The default dataset need not specify a project. For a destination table,
// Java fills each missing component separately, then uses the job project.
func bqQuery(all *config.Object, sql, project string) (map[string]any, error) {
	if err := checkBQOptions(all); err != nil {
		return nil, fmt.Errorf("bq> %w", err)
	}
	query := map[string]any{"query": sql, "useLegacySql": false}
	for _, option := range []struct{ key, field string }{
		{"use_legacy_sql", "useLegacySql"}, {"use_query_cache", "useQueryCache"},
		{"allow_large_results", "allowLargeResults"}, {"flatten_results", "flattenResults"},
	} {
		if value := all.Get(option.key); value != nil {
			flag, err := config.Boolean(value)
			if err != nil {
				return nil, fmt.Errorf("bq> invalid %s", option.key)
			}
			query[option.field] = flag
		}
	}
	for _, option := range []struct{ key, field string }{
		{"priority", "priority"}, {"write_disposition", "writeDisposition"}, {"create_disposition", "createDisposition"},
	} {
		if value := all.Get(option.key); value != nil {
			text, ok := value.(string)
			if !ok || text == "" {
				return nil, fmt.Errorf("bq> invalid %s", option.key)
			}
			query[option.field] = text
		}
	}
	if value := all.Get("maximum_billing_tier"); value != nil {
		tier, err := strconv.ParseInt(fmt.Sprint(value), 10, 32)
		if err != nil {
			return nil, errors.New("bq> invalid maximum_billing_tier")
		}
		query["maximumBillingTier"] = tier
	}
	if value := all.Get("table_definitions"); value != nil {
		tables, ok := value.(*config.Object)
		if !ok {
			return nil, errors.New("bq> expected table_definitions mapping")
		}
		for _, table := range tables.Fields {
			if _, ok := table.Value.(*config.Object); !ok {
				return nil, errors.New("bq> invalid table_definitions entry")
			}
		}
		query["tableDefinitions"] = tables
	}
	if value := all.Get("user_defined_function_resources"); value != nil {
		resources, ok := value.([]any)
		if !ok {
			return nil, errors.New("bq> expected user_defined_function_resources list")
		}
		for _, resource := range resources {
			if _, ok := resource.(*config.Object); !ok {
				return nil, errors.New("bq> invalid user_defined_function_resources entry")
			}
		}
		query["userDefinedFunctionResources"] = resources
	}
	var dataset string
	if value := all.Get("dataset"); value != nil {
		text, _ := value.(string)
		parts := bqDataset.FindStringSubmatch(text)
		if parts == nil {
			return nil, errors.New("bq> invalid dataset")
		}
		dataset = parts[2]
		ref := map[string]string{"datasetId": dataset}
		if parts[1] != "" {
			project = parts[1]
			ref["projectId"] = project
		}
		query["defaultDataset"] = ref
	}
	if value := all.Get("destination_table"); value != nil {
		text, _ := value.(string)
		parts := bqTable.FindStringSubmatch(text)
		if parts == nil || len(parts[3]) > 1024 {
			return nil, errors.New("bq> invalid destination_table")
		}
		if parts[1] != "" {
			project = parts[1]
		}
		if parts[2] != "" {
			dataset = parts[2]
		}
		if dataset == "" {
			return nil, errors.New("bq> destination_table requires a dataset")
		}
		query["destinationTable"] = map[string]string{"projectId": project, "datasetId": dataset, "tableId": parts[3] + parts[4]}
	}
	return query, nil
}
