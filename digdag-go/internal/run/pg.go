package run

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

var queryIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// PGTask carries evaluated inputs to the database worker. Connection secrets
// never travel in the other direction. A non-nil Read consumes one result set.
type PGTask struct {
	Params *config.Object
	SQL    string
	State  PollState
	Log    TaskLog
	Read   func(*sql.Rows, config.PGLimits) (*config.Object, error)
}

func (q *scheduler) runPG(ctx context.Context, n *step, all *config.Object, files workspace, extended bool, log TaskLog) (taskResult, error) {
	query, err := q.templateCommand(ctx, files, all, "query", "SQL", extended)
	if err != nil {
		return taskResult{}, err
	}
	if strings.TrimSpace(query) == "" {
		return taskResult{}, errors.New("pg> requires a SQL template or query")
	}
	if err := workflow.CheckCommand(query); err != nil {
		return taskResult{}, err
	}
	job := PGTask{Params: all, SQL: query, State: n.poll, Log: log}
	mode := "false"
	if v := all.Get("store_last_results"); v != nil {
		mode = fmt.Sprint(v)
	}
	switch mode {
	case "false":
	case "first", "true", "all":
		job.Read = func(rows *sql.Rows, limits config.PGLimits) (*config.Object, error) {
			return pgStore(rows, limits, mode == "all")
		}
	default:
		return taskResult{}, errors.New("pg> store_last_results expects false, first or all")
	}
	if v := all.Get("download_file"); v != nil {
		if job.Read != nil {
			return taskResult{}, errors.New("pg> cannot combine download_file and store_last_results")
		}
		path, err := files.path(v)
		if err != nil {
			return taskResult{}, fmt.Errorf("download_file: %w", err)
		}
		job.Read = func(rows *sql.Rows, _ config.PGLimits) (*config.Object, error) {
			return nil, pgDownload(ctx, files.project, path, rows)
		}
	}
	if job.Read != nil && (all.Get("create_table") != nil || all.Get("insert_into") != nil) {
		return taskResult{}, errors.New("pg> cannot combine a result mode with create_table or insert_into")
	}
	store, poll, err := q.host.PG(ctx, job)
	if err != nil {
		return taskResult{}, err
	}
	if poll != nil && q.attempt != nil {
		if err := q.attempt.SavePoll(n.task, poll, q.attempt.save); err != nil {
			return taskResult{}, err
		}
	}
	return taskResult{store: store, poll: poll}, nil
}
