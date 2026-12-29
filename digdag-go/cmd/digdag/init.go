package main

import (
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

const initUsage = `digdag-go init DIR [-t TYPE] [-c FILE] [-X KEY=VALUE]
    Alias: new. -t, --type: echo (default), sh, ruby, python, td or postgresql.
    postgresql needs a dedicated loopback database. td generates an example only.`

// Unmodified digdag-cli resources. A directory pattern skips __init__.py.
//
//go:embed init_examples init_examples/python/scripts/__init__.py
var examples embed.FS

var exampleHelpers = map[string][]string{
	"echo":       nil,
	"sh":         {"scripts/myscript.sh"},
	"ruby":       {"scripts/myclass.rb"},
	"python":     {"scripts/__init__.py", "scripts/myclass.py"},
	"td":         {"queries/query.sql"},
	"postgresql": {"queries/create_src_table.sql", "queries/insert_data_to_src_table.sql", "queries/summarize_src_table.sql"},
}

func initProject(args []string, globalPath string) error {
	var kind, dir, configPath string
	var logs logOptions
	var endOptions bool
	var count int
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if endOptions || !strings.HasPrefix(arg, "-") {
			dir = arg
			count++
			continue
		}
		if isLogFlag(arg) {
			if err := logs.take(arg, &args); err != nil {
				return err
			}
			continue
		}
		switch arg {
		case "--":
			endOptions = true
		case "--help", "-help", "-h":
			fmt.Fprintln(os.Stderr, "Usage:", initUsage)
			return nil
		case "-t", "--type", "-c", "--config":
			// Like Java, parse common config flags without loading settings.
			dst := &kind
			if arg == "-c" || arg == "--config" {
				dst = &configPath
			}
			if *dst != "" {
				return fmt.Errorf("can only specify %s once", arg)
			}
			if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
				return fmt.Errorf("%s requires a value", arg)
			}
			*dst, args = args[0], args[1:]
		default:
			value, ok := strings.CutPrefix(arg, "-X")
			if !ok {
				key, _, _ := strings.Cut(arg, "=")
				return fmt.Errorf("unsupported init option: %s", key)
			}
			if value == "" && len(args) > 0 {
				value, args = args[0], args[1:]
			}
			if strings.IndexByte(value, '=') < 1 {
				return errors.New("-X expects KEY=VALUE")
			}
		}
	}
	if count != 1 || dir == "" {
		fmt.Fprintln(os.Stderr, "Usage:", initUsage)
		return nil
	}
	if kind == "" {
		kind = "echo"
	}
	helpers, ok := exampleHelpers[kind]
	if !ok {
		return errors.New("--type has an invalid value\nUsage: " + initUsage)
	}
	if configPath == "" {
		configPath = globalPath
	}
	if err := logs.open(config.Inputs{ConfigPath: configPath}, config.Settings{}); err != nil {
		return err
	}
	defer logs.close()
	run.Logf(run.LogDebug, "Creating example project")
	return createExample(dir, kind, helpers)
}

func createExample(dir, kind string, helpers []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	// Cleaning a path through a link followed by ".." can silently select
	// a different destination. Allow explicit parent prefixes (../demo).
	seenName := false
	for part := range strings.SplitSeq(dir, "/") {
		switch part {
		case "", ".":
		case "..":
			if seenName {
				return errors.New("init does not support .. after a directory name")
			}
		default:
			seenName = true
		}
	}
	dir = filepath.Clean(dir)
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	name := filepath.Base(dir)
	if absolute == cwd {
		name = filepath.Base(cwd)
	}
	if !workflow.ValidProjectName(name) || strings.HasPrefix(name, ".") || len(name)+len(".dig") > 255 {
		return fmt.Errorf("invalid workflow name: %q", name)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// OpenRoot follows the last link. Require the opened directory itself
	// at the requested path, and keep all writes anchored there.
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("init requires a real directory: %s", dir)
	}
	file := name + ".dig"
	if exists, err := exampleFileExists(root, file); err != nil {
		return err
	} else if exists {
		fmt.Printf("File %s/%s already exists.\n", dir, file)
		return nil
	}
	keepIgnore, err := exampleFileExists(root, ".gitignore")
	if err != nil {
		return err
	}
	if err := prepareHelpers(root, helpers); err != nil {
		return err
	}
	prefix := "init_examples/" + kind + "/"
	for _, path := range helpers {
		if err := writeExample(root, prefix+path, path); err != nil {
			return err
		}
	}
	if err := writeExample(root, prefix+"workflow.dig", file); err != nil {
		return err
	}
	if !keepIgnore {
		if err := writeExample(root, "init_examples/gitignore", ".gitignore"); err != nil {
			return err
		}
	}
	if err := workflow.CheckWorkflowRoot(name); err != nil {
		fmt.Printf("Done. Rename %s before running or publishing this project: %s\n", exampleArg(file), err)
		return nil
	}
	switch kind {
	case "td":
		fmt.Printf("Done. The %s example requires an operator not supported by digdag-go.\n", kind)
	case "postgresql":
		fmt.Println("Done. Before running this example, configure a dedicated loopback PostgreSQL database. It writes example_access_logs and replaces summarized_data.")
	default:
		fmt.Print("Done. Type ")
		if absolute != cwd {
			fmt.Printf("`cd %s` and then ", exampleArg(dir))
		}
		fmt.Printf("`digdag-go run %s` to run the workflow. Enjoy!\n", exampleArg(file))
	}
	return nil
}

// Each example has at most one helper directory. Check the entire set
// before creating the first file, even if only the last SQL file clashes.
func prepareHelpers(root *os.Root, helpers []string) error {
	if len(helpers) == 0 {
		return nil
	}
	sub := filepath.Dir(helpers[0])
	info, err := root.Lstat(sub)
	if os.IsNotExist(err) {
		return root.Mkdir(sub, 0755)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("init requires a real directory: %s/%s", root.Name(), sub)
	}
	for _, path := range helpers {
		exists, err := exampleFileExists(root, path)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("refusing to overwrite %s/%s", root.Name(), path)
		}
	}
	return nil
}

func exampleFileExists(root *os.Root, path string) (bool, error) {
	info, err := root.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("expected a regular file: %s/%s", root.Name(), path)
	}
	return true, nil
}

func writeExample(root *os.Root, src, dst string) error {
	data, err := examples.ReadFile(src)
	if err != nil {
		return err
	}
	mode := os.FileMode(0644)
	if dst == "scripts/myscript.sh" {
		mode |= 0100
	}
	f, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("incomplete file %s/%s: %w", root.Name(), dst, err)
	}
	fmt.Printf("  Creating %s/%s\n", root.Name(), dst)
	return nil
}

var simpleArg = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

func exampleArg(s string) string {
	if strings.HasPrefix(s, "-") {
		s = "./" + s
	}
	if simpleArg.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
