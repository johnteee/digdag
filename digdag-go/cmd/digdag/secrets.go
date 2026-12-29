package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/server"
)

const secretsUsage = `Usage: digdag-go secrets (--local | --project NAME) [--set KEY=VALUE... | --delete KEY...]
  Alias: secret. Without --set or --delete, list keys (never values).
  --set KEY=VALUE  Also KEY=@FILE (raw file), KEY=- (stdin), @FILE or @- (YAML or JSON map),
                   or KEY alone (prompt without echo)
  --delete KEY     A missing key is not an error
  --local          $DIGDAG_CONFIG_HOME/secrets (default ~/.config/digdag/secrets) for run
  --project NAME   Project secrets on a server: -e URL, -c FILE, -H KEY=VALUE, -X KEY=VALUE
                   --basic-auth USER:PASSWORD (visible in process listings; prefer a private -c file)
  --disable-version-check  Skip the project server compatibility check`

// Secrets.java: options as in JCommander, then every value is read and
// validated before the first write.
func (in *remoteOptions) secretsCommand(args []string) error {
	var project string
	var local bool
	var set, del []string
	values := map[string]*string{"--project": &project, "-e": &in.endpoint, "--endpoint": &in.endpoint, "-c": &in.ConfigPath, "--config": &in.ConfigPath}
	seen := make(map[*string]bool)
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--help" || arg == "-h":
			fmt.Println(secretsUsage)
			return nil
		case isLogFlag(arg):
			if err := in.logs.take(arg, &args); err != nil {
				return err
			}
		case arg == "--local":
			local = true
		case arg == "--disable-version-check":
			if err := in.skipVersionCheck(); err != nil {
				return err
			}
		case arg == "--set" || arg == "--delete":
			// Variable arity: values continue until the next option.
			n := 0
			for n < len(args) && !strings.HasPrefix(args[n], "-") {
				n++
			}
			if n == 0 {
				return fmt.Errorf("Expected a value after parameter %s", arg)
			}
			if arg == "--set" {
				set = append(set, args[:n]...)
			} else {
				del = append(del, args[:n]...)
			}
			args = args[n:]
		case strings.HasPrefix(arg, "-X") && len(arg) > 2:
			in.Properties = append(in.Properties, arg[2:])
		case arg == "-X" || arg == "-H" || arg == "--header" || arg == "--basic-auth" || values[arg] != nil:
			if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
				return fmt.Errorf("%s requires a value", arg)
			}
			value := args[0]
			args = args[1:]
			switch dst := values[arg]; {
			case arg == "-X":
				in.Properties = append(in.Properties, value)
			case dst == nil:
				if err := in.addHeader(arg, value, true); err != nil {
					return err
				}
			case seen[dst]:
				return fmt.Errorf("can only specify %s once", arg)
			default:
				seen[dst] = true
				*dst = value
			}
		case strings.HasPrefix(arg, "-"):
			return errors.New("unsupported secrets option")
		default:
			return errors.New("secrets takes no positional arguments\n" + secretsUsage)
		}
	}
	switch {
	case len(set) > 0 && len(del) > 0:
		return errors.New("Please specify only one of --set or --delete")
	case local && project != "":
		// Java silently prefers --local; never send a command to the wrong store.
		return errors.New("Please specify only one of --local or --project")
	case !local && project == "":
		return errors.New("Please specify either --project or --local")
	case local && in.headers["Authorization"] != "":
		return errors.New("Authorization is only for --project")
	}
	read := func() ([]server.Secret, []string, error) {
		if len(del) == 0 {
			secrets, err := parseSecrets(set)
			return secrets, nil, err
		}
		keys := make(map[string]bool, len(del))
		for _, key := range del {
			if key == "" {
				return nil, nil, errors.New("empty secret key")
			}
			if !config.ValidSecretKey(key) {
				return nil, nil, fmt.Errorf("Invalid secret key: %s", key)
			}
			if keys[key] {
				return nil, nil, fmt.Errorf("Duplicate --delete secret key: '%s'", key)
			}
			keys[key] = true
		}
		return nil, del, nil
	}
	var settings config.Settings
	if !local {
		var err error
		settings, err = in.settings("client")
		if err != nil {
			return err
		}
	}
	var files []string
	if in.logs.dest != "" && in.logs.dest != "-" {
		for _, arg := range set {
			if !strings.HasPrefix(arg, "@") {
				_, arg, _ = strings.Cut(arg, "=")
			}
			if file, ok := strings.CutPrefix(arg, "@"); ok && arg != "@-" {
				files = append(files, file)
			}
		}
	}
	if err := in.logs.open(in.Inputs, settings, files...); err != nil {
		return err
	}
	defer in.logs.close()
	if !local {
		return server.Command{ReadSecrets: read}.Execute("secrets", []string{project}, settings)
	}
	secrets, _, err := read()
	if err != nil {
		return err
	}
	dir := config.SecretsDir()
	switch {
	case len(del) > 0:
		for _, key := range del {
			if err := config.DeleteLocalSecret(dir, key); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Secret '%s' deleted\n", key)
		}
	case len(secrets) > 0:
		for _, s := range secrets {
			if err := config.SetLocalSecret(dir, s.Key, s.Value); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Secret '%s' set\n", s.Key)
		}
	default:
		keys, err := config.ListLocalSecrets(dir)
		if err != nil {
			return err
		}
		for _, key := range keys {
			fmt.Println(key)
		}
	}
	return nil
}

// parseSecrets reads each --set value like Secrets.parseSet. Diagnostics
// name keys and sources, never values.
func parseSecrets(args []string) ([]server.Secret, error) {
	var out []server.Secret
	index := make(map[string]bool)
	stdin := false
	readStdin := func() ([]byte, error) {
		if stdin {
			return nil, errors.New("Can only read once from stdin")
		}
		stdin = true
		return readLimited(os.Stdin)
	}
	for _, arg := range args {
		if arg == "" {
			return nil, errors.New("empty --set value")
		}
		if source, ok := strings.CutPrefix(arg, "@"); ok {
			var data []byte
			var err error
			label := "file: " + source
			switch source {
			case "":
				return nil, errors.New("expected @FILE or @-")
			case "-":
				label = "stdin"
				data, err = readStdin()
			default:
				data, err = readFile(source)
			}
			if err != nil {
				return nil, err
			}
			pairs, err := secretMap(data, label)
			if err != nil {
				return nil, err
			}
			for _, p := range pairs {
				if index[p.Key] {
					return nil, fmt.Errorf("Duplicate secret key: '%s' in %s", p.Key, label)
				}
				index[p.Key] = true
				out = append(out, p)
			}
			continue
		}
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			if stdin {
				return nil, errors.New("Stdin already read")
			}
			hidden, err := readHidden(arg)
			if err != nil {
				return nil, err
			}
			key, value = arg, hidden
		} else {
			if key == "" {
				return nil, errors.New("expected KEY=VALUE")
			}
			if index[key] {
				return nil, fmt.Errorf("Duplicate --set secret key: '%s'", key)
			}
			switch {
			case value == "":
				// Java fails here too; use KEY=@FILE with an empty file instead.
				return nil, fmt.Errorf("Expected a value for secret key '%s'", key)
			case value == "-":
				data, err := readStdin()
				if err != nil {
					return nil, err
				}
				value = string(data)
			case strings.HasPrefix(value, "@"):
				if value == "@" {
					return nil, errors.New("expected KEY=@FILE")
				}
				data, err := readFile(value[1:])
				if err != nil {
					return nil, err
				}
				value = string(data)
			}
		}
		index[key] = true
		out = append(out, server.Secret{Key: key, Value: value})
	}
	for _, s := range out {
		if !config.ValidSecretKey(s.Key) {
			return nil, fmt.Errorf("Invalid secret key: %s", s.Key)
		}
		if !config.ValidSecretValue(s.Value) || strings.IndexByte(s.Value, 0) >= 0 {
			return nil, fmt.Errorf("Invalid secret value for key: %s", s.Key)
		}
	}
	return out, nil
}

// One byte over the limit is enough to reject a value.
func readLimited(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, config.MaxSecretValue+1))
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f)
}

// A YAML or JSON mapping of keys to scalar values.
func secretMap(data []byte, source string) ([]server.Secret, error) {
	invalid := fmt.Errorf("Invalid key/value in %s", source)
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if d.Decode(&doc) != nil || d.Decode(new(yaml.Node)) != io.EOF || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, invalid
	}
	m := doc.Content[0]
	var out []server.Secret
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Value == "" || k.Tag == "!!merge" || v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
			return nil, invalid
		}
		for _, p := range out {
			if p.Key == k.Value {
				return nil, fmt.Errorf("Duplicate secret key: '%s' in %s", k.Value, source)
			}
		}
		out = append(out, server.Secret{Key: k.Value, Value: v.Value})
	}
	return out, nil
}

// readHidden reads one line from a terminal on stdin without echo, like
// System.console().readPassword. There is no fallback to visible input.
func readHidden(key string) (string, error) {
	fd := int(os.Stdin.Fd())
	saved, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return "", fmt.Errorf("no terminal to read secret '%s'; use %s=- or %s=@FILE", key, key, key)
	}
	hidden := *saved
	hidden.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &hidden); err != nil {
		return "", err
	}
	restore := func() { unix.IoctlSetTermios(fd, ioctlSetTermios, saved) }
	// Every terminating signal from the terminal must restore echo.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-signals:
			restore()
			fmt.Fprintln(os.Stderr)
			os.Exit(128 + int(sig.(syscall.Signal)))
		case <-done:
		}
	}()
	defer func() {
		close(done)
		signal.Stop(signals)
		restore()
	}()
	fmt.Fprintf(os.Stderr, "%s:", key)
	var line []byte
	var b [1]byte
	for {
		n, err := os.Stdin.Read(b[:])
		if n == 1 && b[0] != '\n' {
			// Keep consuming the line: the shell must never read the rest.
			// One byte over the limit is enough to reject the value.
			if len(line) <= config.MaxSecretValue {
				line = append(line, b[0])
			}
			continue
		}
		fmt.Fprintln(os.Stderr)
		if n == 0 && err != nil && len(line) == 0 {
			return "", fmt.Errorf("cannot read secret '%s'", key)
		}
		break
	}
	return strings.TrimSuffix(string(line), "\r"), nil
}
