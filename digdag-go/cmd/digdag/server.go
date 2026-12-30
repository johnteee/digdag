package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/server"
)

type remoteOptions struct {
	config.Inputs
	endpoint            string
	headers             map[string]string
	disableVersionCheck bool
	logs                logOptions
}

func (in *remoteOptions) addHeader(flag, value string, client bool) error {
	var name string
	if flag == "--basic-auth" {
		var err error
		value, err = config.BasicAuthorization(value)
		if err != nil {
			return err
		}
		name = "Authorization"
	} else {
		var ok bool
		name, value, ok = strings.Cut(value, "=")
		if !ok {
			return errors.New("--header expects KEY=VALUE")
		}
	}
	name, err := config.APIHeader(name, value, client)
	if err != nil {
		return err
	}
	if in.headers == nil {
		in.headers = make(map[string]string)
	}
	if _, ok := in.headers[name]; ok {
		return errors.New("can only specify each HTTP header once, including --basic-auth")
	}
	in.headers[name] = value
	return nil
}

func (in *remoteOptions) skipVersionCheck() error {
	if in.disableVersionCheck {
		return errors.New("can only specify --disable-version-check once")
	}
	in.disableVersionCheck = true
	return nil
}

func (in *remoteOptions) settings(mode string) (config.Settings, error) {
	s, err := in.Load(mode)
	if err != nil {
		return config.Settings{}, err
	}
	if in.endpoint != "" {
		s.Endpoint = in.endpoint
	}
	if s.Headers == nil {
		s.Headers = in.headers
	} else {
		for k, v := range in.headers {
			s.Headers[k] = v
		}
	}
	s.DisableVersionCheck = in.disableVersionCheck
	if mode == "client" && !s.DisableVersionCheck && s.VersionCheckMode == "" {
		// System.console() requires terminals on both stdin and stdout.
		terminal := func(f *os.File) bool {
			_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlGetTermios)
			return err == nil
		}
		if terminal(os.Stdin) && terminal(os.Stdout) {
			s.VersionCheckMode = "interactive"
		}
	}
	return s, nil
}

func (in *remoteOptions) remote(action string, args []string) (err error) {
	opts := server.Command{ProjectDir: "."}
	var bind, port, database, sqlite string
	var memory, disableScheduler, disableLocalAgent, disableExecutor bool
	flags := map[string]*bool{}
	values := map[string]*string{"-c": &in.ConfigPath, "--config": &in.ConfigPath}
	serving := action == "server" || action == "scheduler"
	if serving {
		flags["--memory"], flags["-m"] = &memory, &memory
		values["--database"], values["-o"] = &database, &database
		values["--sqlite"] = &sqlite
		values["--task-log"], values["-O"] = &in.TaskLog, &in.TaskLog
		values["--access-log"], values["-A"] = &in.AccessLog, &in.AccessLog
		flags["--disable-scheduler"] = &disableScheduler
		flags["--disable-local-agent"] = &disableLocalAgent
		flags["--disable-executor-loop"] = &disableExecutor
		values["--bind"], values["-b"] = &bind, &bind
		values["--port"], values["-n"] = &port, &port
		values["--max-task-threads"] = &in.MaxTaskThreads
	} else if action != "archive" {
		values["-e"], values["--endpoint"] = &in.endpoint, &in.endpoint
	}
	params := action == "start" || action == "retry" || serving
	if params {
		values["-P"], values["--params-file"] = &in.ParamsFile, &in.ParamsFile
	}
	switch action {
	case "log":
		flags["-f"], flags["--follow"] = &opts.Follow, &opts.Follow
		flags["-v"], flags["--verbose"] = &opts.Verbose, &opts.Verbose
	case "push":
		values["--schedule-from"] = &opts.ScheduleFrom
		flags["--copy-outgoing-symlinks"] = &opts.CopyOutgoingSymlinks
	case "archive":
		flags["--copy-outgoing-symlinks"] = &opts.CopyOutgoingSymlinks
	case "delete":
		flags["--force"] = &opts.Force
	case "reschedule":
		values["-s"], values["--skip"] = &opts.Count, &opts.Count
		values["-t"], values["--skip-to"] = &opts.SkipTo, &opts.SkipTo
		values["-a"], values["--run-at"] = &opts.RunAt, &opts.RunAt
	case "backfill":
		values["-f"], values["--from"] = &opts.From, &opts.From
		values["--count"], values["--name"] = &opts.Count, &opts.Name
	case "start":
		values["--session"], values["--retry"] = &opts.Session, &opts.Name
	case "retry":
		values["--resume-from"], values["--name"] = &opts.From, &opts.Name
		flags["--keep-revision"], flags["--latest-revision"] = &opts.Keep, &opts.Latest
		flags["--all"], flags["--resume"] = &opts.All, &opts.Resume
	case "workflows":
		values["--order"] = &opts.Order
		fallthrough
	case "projects":
		values["--last-id"], values["--count"] = &opts.LastID, &opts.Count
		fallthrough
	case "revisions":
		values["--name"] = &opts.Name
	case "attempts":
		flags["--include-retried"] = &opts.IncludeRetried
		fallthrough
	case "sessions":
		values["-i"], values["--last-id"] = &opts.LastID, &opts.LastID
		values["-s"], values["--page-size"] = &opts.PageSize, &opts.PageSize
	}
	switch action {
	case "projects", "workflows", "attempts", "attempt", "tasks", "task", "sessions", "start", "retry":
		values["--format"] = &opts.Format
	}
	if action == "start" || action == "retry" || action == "backfill" || action == "reschedule" {
		flags["--dry-run"], flags["-d"] = &opts.DryRun, &opts.DryRun
	}
	if action == "push" || action == "archive" || action == "scheduler" {
		values["--project"] = &opts.ProjectDir
	}
	if action == "archive" || action == "download" {
		values["-o"], values["--output"] = &opts.Output, &opts.Output
	}
	switch action {
	case "push", "upload", "download":
		values["-r"] = &opts.Revision
		fallthrough
	case "start", "retry", "workflows":
		values["--revision"] = &opts.Revision
	}
	var positional []string
	seen := make(map[*string]bool)
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--help" || arg == "-h" || arg == "-help":
			if action == "version" {
				fmt.Fprintln(os.Stderr, "Usage: digdag-go version [-e URL] [-c FILE] [-H KEY=VALUE] [--basic-auth USER:PASSWORD] [-X KEY=VALUE]")
			} else {
				fmt.Println(usage)
			}
			return nil
		case isLogFlag(arg):
			if err := in.logs.take(arg, &args); err != nil {
				return err
			}
			continue
		case arg == "--disable-version-check" && !serving && action != "archive":
			if err := in.skipVersionCheck(); err != nil {
				return err
			}
			continue
		case flags[arg] != nil:
			*flags[arg] = true
			continue
		case strings.HasPrefix(arg, "-X") && len(arg) > 2:
			in.Properties = append(in.Properties, arg[2:])
			continue
		case !strings.HasPrefix(arg, "-"):
			if arg == "" {
				return errors.New("empty argument")
			}
			positional = append(positional, arg)
			continue
		}
		dst := values[arg]
		header := action != "archive" && (arg == "-H" || arg == "--header" || !serving && arg == "--basic-auth")
		if dst == nil && arg != "-X" && !header && !(params && (arg == "-p" || arg == "--param")) {
			return fmt.Errorf("unsupported %s option", action)
		}
		if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
			return fmt.Errorf("%s requires a value", arg)
		}
		value := args[0]
		args = args[1:]
		switch arg {
		case "-p", "--param":
			in.Params = append(in.Params, value)
		case "-X":
			in.Properties = append(in.Properties, value)
		case "-H", "--header", "--basic-auth":
			if err := in.addHeader(arg, value, !serving); err != nil {
				return err
			}
		default:
			if seen[dst] {
				return fmt.Errorf("can only specify %s once", arg)
			}
			seen[dst] = true
			*dst = value
		}
	}
	mode := "client"
	if serving {
		if action == "scheduler" && len(positional) != 0 {
			return errors.New("scheduler takes no positional arguments; use --project DIR")
		}
		if action == "server" && (len(positional) != 0 || !memory && database == "" && sqlite == "" && in.ConfigPath == "") {
			return errors.New("server requires --memory, --database DIR, --sqlite DIR or --config FILE and no positional arguments")
		}
		if memory && database != "" || sqlite != "" && (memory || database != "") {
			return errors.New("cannot combine --memory, --database and --sqlite")
		}
		mode = action
	}
	if action == "version" {
		fmt.Println("Client version:", config.Version)
		defer func() {
			if err != nil {
				fmt.Println("An error happened during getting Server version.")
			}
		}()
	}
	settings, err := in.settings(mode)
	if err != nil {
		return err
	}
	if serving {
		if sqlite != "" {
			if _, set := settings.Database["path"]; set || settings.Database["type"] != "" {
				return errors.New("--sqlite conflicts with database.type or database.path")
			}
			if settings.Database == nil {
				settings.Database = make(map[string]string)
			}
			settings.Database["type"], settings.Database["path"] = "sqlite", sqlite
		}
		kind := settings.Database["type"]
		if memory && kind != "" && kind != "memory" || database != "" && kind != "" {
			return errors.New("database.type conflicts with the selected server storage")
		}
		if action == "scheduler" {
			settings.Scheduler.Dir = opts.ProjectDir
		} else if !memory && database == "" && kind == "" {
			return errors.New("set database.type or select --memory, --database DIR or --sqlite DIR")
		}
		settings.DatabaseDir = database
		if bind != "" {
			settings.Bind = bind
		}
		if port != "" {
			settings.Port = port
		}
		settings.DisableScheduler = settings.DisableScheduler || disableScheduler
		settings.DisableLocalAgent = settings.DisableLocalAgent || disableLocalAgent
		settings.DisableExecutor = settings.DisableExecutor || disableExecutor
		if err := in.logs.open(in.Inputs, settings); err != nil {
			return err
		}
		defer in.logs.close()
		return server.Serve(settings)
	}
	var archive string
	if action == "upload" && len(positional) > 0 {
		archive = positional[0]
	}
	if err := in.logs.open(in.Inputs, settings, opts.Output, archive); err != nil {
		return err
	}
	defer in.logs.close()
	run.Logf(run.LogDebug, "Executing %s", action)
	return opts.Execute(action, positional, settings)
}
