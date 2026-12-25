package run

import (
	"errors"
	"fmt"
	"io"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// Results are immutable once handed to the scheduler. Never persist the
// producer's full input or local parameters as part of its output.
type taskResult struct {
	export, store, subtasks *config.Object
	reset                   []string // namespace followed by keys to replace, not merge
	poll                    *Poll    // pending, never published as a result
}

func (r taskResult) resetParams(base *config.Object) *config.Object {
	for _, key := range r.reset[1:] {
		base = base.Without(r.reset[0], key)
	}
	return base
}

func (r taskResult) encode() (string, error) {
	payload := &config.Object{}
	if r.export != nil && len(r.export.Fields) > 0 {
		payload.Set("export_params", r.export)
	}
	if r.store != nil && len(r.store.Fields) > 0 {
		payload.Set("store_params", r.store)
	}
	if r.subtasks != nil && len(r.subtasks.Fields) > 0 {
		payload.Set("subtask_config", r.subtasks)
	}
	if len(payload.Fields) == 0 {
		return "", nil
	}
	return config.JSON(payload)
}

func decodeResult(input io.Reader) (taskResult, error) {
	value, err := config.DecodeJSON(input)
	if err != nil {
		return taskResult{}, fmt.Errorf("invalid result JSON: %w", err)
	}
	obj, ok := value.(*config.Object)
	if !ok {
		return taskResult{}, errors.New("expected a result object")
	}
	var r taskResult
	for _, f := range obj.Fields {
		section, ok := f.Value.(*config.Object)
		if !ok {
			return taskResult{}, fmt.Errorf("%s must be a mapping", f.Key)
		}
		switch f.Key {
		case "error":
			// A script's error report is diagnostic only on nonzero exit.
			continue
		case "subtask_config":
			if len(section.Fields) > 0 {
				r.subtasks = section
			}
		case "export_params", "store_params":
			if err := workflow.ValidateParams(section); err != nil {
				return taskResult{}, fmt.Errorf("%s: %w", f.Key, err)
			}
			if len(section.Fields) != 0 {
				if f.Key == "export_params" {
					r.export = section
				} else {
					r.store = section
				}
			}
		default:
			return taskResult{}, fmt.Errorf("unsupported result field %q", f.Key)
		}
	}
	return r, nil
}
