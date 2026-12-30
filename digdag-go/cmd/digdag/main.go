package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/server"
)

const checkUsage = `digdag-go check [--compat [--target local|server|scheduler]] [WORKFLOW[.dig]] [--project DIR] [-c FILE] [-X KEY=VALUE] [-P FILE] [-p KEY=VALUE]`

const usage = `Usage: digdag-go run [options] WORKFLOW[.dig] [+task] [options]
Alias: r. Run a trusted local workflow or a named subtree.
Operators: sh>, py>, rb> and embulk> (optionally in docker:), if>, for_each>, loop>, for_range>, call>, require>, wait>,
  http> and http_call> (numeric loopback HTTP or explicitly allowed origins),
  mail>, pg>, param_set> and param_get> (loopback or explicitly allowed TLS endpoints),
  notify>, echo>, fail>.
  -c, --config FILE   Properties file instead of the default config
  -X KEY=VALUE Set a property (repeatable)
  -l, --log-level LEVEL   Diagnostics: error, warn, info (default), debug or trace
  -L, --log FILE          Append diagnostics to FILE, or - for stdout
  -P, --params-file FILE  YAML or JSON parameters
  -p, --param KEY=VALUE   Set a parameter, including dotted keys (repeatable)
  --project DIR       Project directory (default: current directory)
  -o, --save DIR      Go state relative to project (default: .digdag/status)
  --no-save           Do not restore or save results. Last session time still uses -o.
                      Cannot combine with --goal or --end; use +task for a subtree.
  -O, --task-log DIR  Save unredacted gzip task logs (run, server or scheduler; separate from state)
  -t, --session TIME  last (default), schedule, daily, hourly or "yyyy-MM-dd[ HH:mm:ss]"
  -a, --rerun         Ignore saved results
  -d, --dry-run       Evaluate without invoking operators; saves successes unless using --no-save
  -E, --show-params   Print unredacted task parameters before execution; -dE combines both flags
  -s, --start +NAME   Reuse saved results only for prerequisites of NAME
  -g, --goal +NAME    Run NAME's subtree and any unsaved prerequisites
  -e, --end +NAME     Stop before NAME (only its prerequisites can run)
  --max-task-threads N  Limit concurrent tasks across the workflow

  ` + initUsage + `
  ` + checkUsage + `
    Alias: c. Show all definitions, input parameters and schedules without running tasks or saving state.
    --compat  Report static Go migration issues instead, without printing parameter values.
  digdag-go archive [--project DIR] [-o FILE] [--copy-outgoing-symlinks]  Create a new file (default digdag.archive.tar.gz)
  digdag-go --version  Print the client version without contacting a server

Trusted users only; loopback listener, optional Basic authentication, no sandbox:
  Server-only operators: s3_wait>, gcs_wait>, bq>, bq_load>, bq_extract> and bq_ddl>.
    Project credentials and authorized endpoints required; load, extract and DDL require separate grants.
  digdag-go version  Show client and server versions without a compatibility check
  digdag-go server (--memory | -o DIR | --sqlite DIR | -c FILE) [-O DIR] [-A DIR] [--bind 127.0.0.1] [--port 65432] [--disable-scheduler] [--disable-local-agent] [--disable-executor-loop]
  digdag-go scheduler [--project DIR] [server options] [-P FILE] [-p KEY=VALUE]
    Alias: sched. Watch and run project "default" in place. Memory by default; no uploads.
    --disable-scheduler stops timers, not reload, manual starts or recovery.
    --disable-local-agent queues tasks without running operators. --disable-executor-loop admits attempts without dispatching tasks.
  -o, --database DIR  Dedicated Go history directory (not H2)
  --sqlite DIR        Dedicated Go SQLite history directory (digdag-go.sqlite)
  -c, --config FILE   Server properties; database.type=sqlite with database.path=DIR or a dedicated PostgreSQL database
  digdag-go push PROJECT [--project DIR] [-r REVISION] [--schedule-from INSTANT] [--copy-outgoing-symlinks]
  digdag-go upload ARCHIVE PROJECT [-r REVISION]
  digdag-go download PROJECT [-r REVISION] [-o DIR]  Extract to a new or empty directory
  -r, --revision NAME   Upload as NAME or download NAME instead of the latest revision
  -o, --output PATH     Archive file or download directory (default: project name for download)
  digdag-go delete PROJECT [--force]  Delete a project and its schedules after a y/N prompt (no undo)
  digdag-go schedules
  digdag-go enable|disable ID | PROJECT [WORKFLOW]
  digdag-go reschedule (ID | PROJECT WORKFLOW) (--skip N | --skip-to INSTANT|now) [--run-at INSTANT] [-d]
  digdag-go backfill (ID | PROJECT WORKFLOW) --from "yyyy-MM-dd[ HH:mm:ss]" [--count N] [--name NAME] [-d]
  INSTANT: "yyyy-MM-dd HH:mm:ss +0000" or Unix seconds. -d, --dry-run: preview only.
  digdag-go start PROJECT WORKFLOW --session TIME [--revision NAME] [--retry NAME] [--dry-run] [--format java]
  digdag-go log ATTEMPT_ID [+TASK_PREFIX] [-v|--verbose] [-f|--follow]
  digdag-go kill ATTEMPT_ID   Request cancellation; check attempt and tasks for the outcome
  digdag-go retry ATTEMPT_ID [--name NAME] [-d|--dry-run | --format java]
      (--keep-revision | --latest-revision | --revision NAME)
      (--all | --resume | --resume-from +TASK)
    -d, --dry-run  Preview result reuse as JSON without starting an attempt (Go server only).
    --format java  Include parameters in start and retry receipts and start previews.
  digdag-go projects [PROJECT] | revisions PROJECT [--name REVISION]
  digdag-go workflows [PROJECT [WORKFLOW] [--revision NAME]]
    Global projects and workflows: --name SUBSTRING, --count N, --last-id ID
    Global workflows: --order asc|desc
  digdag-go sessions [PROJECT [WORKFLOW]] | session ID
  digdag-go attempts [SESSION_ID] [--include-retried] | attempt ID | tasks ATTEMPT_ID
    --format json|java  JSON (default) or Java CLI text for projects, workflows, sessions, attempts, tasks and their aliases
    Lists: -i, --last-id ID (exclusive); -s, --page-size N (attempts and project sessions)
    Aliases: project, workflow, session, task, schedule, logs
  digdag-go secrets (--local | --project NAME) [--set KEY=VALUE... | --delete KEY...]
    Alias: secret. List, set or delete keys for run (--local) or a server project.
Client: -e URL (default http://127.0.0.1:65432), -c FILE, -H KEY=VALUE.
  Remote API: verified HTTPS through a trusted reverse proxy; HTTP only on numeric loopback.
  --basic-auth USER:PASSWORD  Visible in process listings; prefer client.http.headers.Authorization in a private -c file.
  --disable-version-check  Skip the compatibility check for this client command
Start and retry: -P FILE, -p KEY=VALUE. Start TIME: daily, hourly, now or "yyyy-MM-dd[ HH:mm:ss]".`

func main() {
	var err error
	if len(os.Args) == 3 && os.Args[1] == "__evaluate" {
		err = run.EvaluateWorker(os.Args[2])
	} else {
		// Goja reads the process timezone. Set it once, before any HTTP or
		// database workers start. Other commands (notably check) use the OS zone.
		if len(os.Args) > 1 {
			_, args := globalConfig(os.Args[1:])
			switch args[0] {
			case "run", "r", "server", "scheduler", "sched":
				time.Local = time.UTC
			}
		}
		err = execute(os.Args[1:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// A command's own -c takes precedence over one supplied before its name.
func globalConfig(args []string) (string, []string) {
	if len(args) >= 3 && (args[0] == "-c" || args[0] == "--config") && args[1] != "" && !strings.HasPrefix(args[1], "-") {
		return args[1], args[2:]
	}
	return "", args
}

func execute(args []string) error {
	if slices.Contains(args, "--version") {
		fmt.Println(config.Version)
		return nil
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	path, args := globalConfig(args)
	var logs logOptions
	in := remoteOptions{Inputs: config.Inputs{ConfigPath: path}}
	check := args[0] == "check" || args[0] == "c"
	switch args[0] {
	case "init", "new":
		return initProject(args[1:], path)
	case "secrets", "secret":
		return in.secretsCommand(args[1:])
	case "scheduler", "sched":
		return in.remote("scheduler", args[1:])
	case "project", "workflow", "session", "schedule":
		return in.remote(args[0]+"s", args[1:])
	case "logs":
		return in.remote("log", args[1:])
	case "server", "archive", "push", "upload", "download", "delete", "start", "retry", "kill", "projects", "workflows", "revisions", "attempts", "attempt", "tasks", "task", "sessions",
		"schedules", "enable", "disable", "reschedule", "backfill", "log", "version":
		return in.remote(args[0], args[1:])
	case "run", "r", "check", "c":
		args = args[1:]
	case "--help", "-h":
		fmt.Println(usage)
		return nil
	default:
		return errors.New(usage)
	}

	compat := check && slices.Contains(args, "--compat")
	var seenCompat, seenTarget bool
	// Digdag accepts options on both sides of the workflow name.
	opts := run.Options{Project: ".", Save: ".digdag/status", Session: "last"}
	once := func(dst *string, flag, value string) error {
		if *dst != "" {
			return fmt.Errorf("can only specify %s once", flag)
		}
		*dst = value
		return nil
	}
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if isLogFlag(arg) {
			if err := logs.take(arg, &args); err != nil {
				return err
			}
			continue
		}
		if compat && arg == "--compat" {
			if seenCompat {
				return errors.New("can only specify --compat once")
			}
			seenCompat = true
			continue
		}
		if check && (arg == "--target" || strings.HasPrefix(arg, "--target=")) {
			if !compat {
				return errors.New("--target is only valid with check --compat")
			}
			if seenTarget {
				return errors.New("can only specify --target once")
			}
			seenTarget = true
			value, inline := strings.CutPrefix(arg, "--target=")
			if !inline {
				if len(args) == 0 {
					return errors.New("--target requires local, server or scheduler")
				}
				value, args = args[0], args[1:]
			}
			switch value {
			case "local", "server", "scheduler":
				opts.Inputs.CheckTarget = value
			default:
				return errors.New("--target expects local, server or scheduler")
			}
			continue
		}
		if !check {
			switch arg {
			case "--no-save":
				if opts.NoSave {
					return errors.New("can only specify --no-save once")
				}
				opts.NoSave = true
				continue
			case "-a", "--rerun", "--all":
				opts.Rerun = true
				continue
			case "-d", "--dry-run":
				opts.Inputs.DryRun = true
				continue
			case "-E", "--show-params":
				opts.Inputs.ShowParams = true
				continue
			case "-dE":
				opts.Inputs.DryRun, opts.Inputs.ShowParams = true, true
				continue
			}
		}
		switch arg {
		case "--help", "-h":
			fmt.Println(usage)
			return nil
		case "-o", "--save", "-O", "--task-log", "-t", "--session", "--session-time",
			"-s", "--start", "-g", "--goal", "-e", "--end", "--max-task-threads":
			if check {
				return fmt.Errorf("unsupported check option: %s", arg)
			}
			fallthrough
		case "--project", "-c", "--config", "-X", "-P", "--params-file", "-p", "--param":
			if len(args) == 0 || args[0] == "" || arg != "--max-task-threads" && strings.HasPrefix(args[0], "-") {
				return fmt.Errorf("%s requires a value", arg)
			}
			var err error
			switch arg {
			case "-s", "--start":
				err = once(&opts.Start, "--start", args[0])
			case "-g", "--goal":
				err = once(&opts.Goal, "--goal", args[0])
			case "-e", "--end":
				err = once(&opts.End, "--end", args[0])
			case "--max-task-threads":
				err = once(&opts.Inputs.MaxTaskThreads, arg, args[0])
			case "--project":
				opts.Project = args[0]
			case "-o", "--save":
				opts.Save = args[0]
			case "-O", "--task-log":
				err = once(&opts.Inputs.TaskLog, "--task-log", args[0])
			case "-t", "--session", "--session-time":
				opts.Session = args[0]
			case "-c", "--config":
				err = once(&opts.Inputs.ConfigPath, "--config", args[0])
			case "-X":
				opts.Inputs.Properties = append(opts.Inputs.Properties, args[0])
			case "-P", "--params-file":
				err = once(&opts.Inputs.ParamsFile, "-P", args[0])
			case "-p", "--param":
				opts.Inputs.Params = append(opts.Inputs.Params, args[0])
			}
			if err != nil {
				return err
			}
			args = args[1:]
		default:
			if value, ok := strings.CutPrefix(arg, "-X"); ok {
				opts.Inputs.Properties = append(opts.Inputs.Properties, value)
				continue
			}
			if strings.HasPrefix(arg, "-") {
				if compat {
					return errors.New("unsupported check --compat option")
				}
				key, _, _ := strings.Cut(arg, "=")
				if check {
					return fmt.Errorf("unsupported check option: %s", key)
				}
				return fmt.Errorf("unsupported run option: %s", key)
			}
			switch {
			case arg == "":
				return errors.New(usage)
			case opts.Workflow == "":
				opts.Workflow = arg
			case compat:
				return errors.New("usage: " + checkUsage)
			case check:
				fmt.Fprintln(os.Stderr, "Usage:", checkUsage)
				return nil
			case opts.Subtree == "":
				opts.Subtree = arg
			default:
				return errors.New("expected one workflow and at most one task pattern")
			}
		}
	}
	if opts.Inputs.ConfigPath == "" {
		opts.Inputs.ConfigPath = path
	}
	if compat {
		if logs.dest != "" {
			return errors.New("check --compat does not write a process log")
		}
		return server.CheckCompatibility(opts)
	}
	if check {
		if err := logs.open(opts.Inputs, config.Settings{}); err != nil {
			return err
		}
		defer logs.close()
		run.Logf(run.LogDebug, "Checking workflow definitions")
		return run.Check(opts)
	}
	if opts.Workflow == "" {
		return errors.New(usage)
	}
	// Java bypasses even range exclusions in this mode. Never silently run
	// tasks beyond an explicit goal or stopping point.
	if opts.NoSave && (opts.Goal != "" || opts.End != "") {
		return errors.New("--no-save cannot be combined with --goal or --end; use a positional +task to run a subtree")
	}
	settings, err := opts.Inputs.Load("run")
	if err != nil {
		return err
	}
	save := opts.Save
	if !filepath.IsAbs(save) {
		save = filepath.Join(opts.Project, save)
	}
	if err := logs.open(opts.Inputs, settings, save); err != nil {
		return err
	}
	defer logs.close()
	return server.Local(opts, settings)
}
