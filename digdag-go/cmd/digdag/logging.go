package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/server"
)

// Parse in each command's option loop, not in a second pass that would have
// to know every command's flags and their arities.
type logOptions struct {
	level    run.LogLevel
	levelSet bool
	dest     string
	file     *os.File
}

func isLogFlag(arg string) bool {
	return arg == "-l" || arg == "--log-level" || arg == "-L" || arg == "--log"
}

func (o *logOptions) take(flag string, args *[]string) error {
	if len(*args) == 0 || (*args)[0] == "" || len((*args)[0]) > 1 && strings.HasPrefix((*args)[0], "-") {
		return fmt.Errorf("%s requires a value", flag)
	}
	value := (*args)[0]
	*args = (*args)[1:]
	if flag == "-l" || flag == "--log-level" {
		if o.levelSet {
			return errors.New("can only specify -l once")
		}
		level, err := run.ParseLogLevel(value)
		if err != nil {
			return err
		}
		o.level, o.levelSet = level, true
	} else {
		if o.dest != "" {
			return errors.New("can only specify -L once")
		}
		o.dest = value
	}
	return nil
}

func (o *logOptions) open(in config.Inputs, settings config.Settings, extra ...string) error {
	if !o.levelSet && o.dest == "" {
		return nil
	}
	if !o.levelSet {
		o.level = run.LogInfo
	}
	var w io.Writer = os.Stderr
	switch o.dest {
	case "":
	case "-":
		w = os.Stdout
	default:
		path := in.ConfigPath
		if path == "" {
			path = filepath.Join(config.ConfigHome(), "config")
		}
		file, err := server.OpenProcessLog(o.dest, settings, append(extra, path, in.ParamsFile, config.SecretsDir())...)
		if err != nil {
			return fmt.Errorf("-L: %w", err)
		}
		o.file, w = file, file
	}
	run.SetDiagnostics(o.level, w, o.dest != "")
	return nil
}

func (o *logOptions) close() {
	if o.levelSet || o.dest != "" {
		run.SetDiagnostics(run.LogInfo, nil, false)
	}
	if o.file != nil {
		o.file.Close()
	}
}
