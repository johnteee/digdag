package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Goja's Date and Moment use time.Local, which cannot be switched in a live
// HTTP process. Evaluate a non-UTC task in a copy of this executable, passing
// only ordered input values through pipes, not process arguments or files.
type evaluation struct {
	Input    *config.Object
	Params   *config.Object
	Extended bool
	DryRun   bool
}

func (e evaluation) evaluate(ctx context.Context) (*config.Object, error) {
	all, err := config.Evaluate(ctx, e.Input, e.Params, e.Extended)
	// Java evaluates error.message again in _error. Preserve a failed
	// reference in a preview before the worker boundary erases its type.
	var missing config.MissingVariable
	if e.DryRun && errors.As(err, &missing) {
		err = fmt.Errorf("evaluating ${%s}: %w", string(missing), err)
	}
	return all, err
}

func (e evaluation) inZone(ctx context.Context, zone *time.Location) (*config.Object, error) {
	if zone == time.UTC {
		return e.evaluate(ctx)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, "__evaluate", zone.String())
	cmd.Env = taskEnv(cmd)
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, fmt.Errorf("evaluation: %s", bytes.TrimSpace(exit.Stderr))
		}
		return nil, err
	}
	var result config.Object
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// EvaluateWorker runs only in the short-lived evaluator process.
func EvaluateWorker(zone string) error {
	loc, err := schedule.StoredLocation(zone)
	if err != nil {
		return err
	}
	time.Local = loc
	var e evaluation
	if err := json.NewDecoder(os.Stdin).Decode(&e); err != nil {
		return err
	}
	if e.Input == nil || e.Params == nil {
		return errors.New("missing evaluator input")
	}
	result, err := e.evaluate(context.Background())
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
