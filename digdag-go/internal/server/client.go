package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

type Command struct {
	ProjectDir              string
	Output                  string
	Session                 string
	Revision                string
	Keep, Latest            bool
	All, Resume             bool
	From                    string
	Name                    string
	DryRun                  bool
	IncludeRetried          bool
	Format                  string
	LastID, PageSize, Order string
	Follow, Verbose         bool
	ScheduleFrom            string
	Count                   string
	SkipTo                  string
	RunAt                   string
	Force                   bool // delete without the y/N prompt
	CopyOutgoingSymlinks    bool
	// Delay even prompting for secrets until the version and project checks pass.
	ReadSecrets func() (set []Secret, del []string, err error)
}

type Secret struct{ Key, Value string }

type client struct {
	base    string
	headers map[string]string
}

// Only the CLI can select a remote origin. Keep storage and notifications
// on their own transports. A redirect is never another API endpoint.
var apiHTTP = &http.Client{
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			// Transport can detach a pending dial from the request deadline.
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return dialService(ctx, address)
		},
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     30 * time.Second,
	},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c client) sensitive() bool {
	return c.headers["Authorization"] != "" || strings.HasPrefix(c.base, "https://")
}

func (c client) call(method, path string, data []byte, kind string, out any) error {
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	r, err := http.NewRequest(method, c.base+"/api/"+path, body)
	if err != nil {
		return err
	}
	for k, v := range c.headers {
		r.Header.Set(k, v)
	}
	if data != nil {
		r.Header.Set("Content-Type", kind)
	}
	readOnly := method == http.MethodGet || path == retryPreviewPath
	private := c.sensitive()
	resp, err := apiHTTP.Do(r)
	if err != nil {
		// Transport errors can contain a server-supplied reason, URL or
		// malformed Location. Even a custom loopback header can be a credential.
		if private || len(c.headers) != 0 {
			err = errors.New("API connection failed; check the endpoint and TLS certificate")
		}
		if !readOnly {
			return fmt.Errorf("submission outcome unknown; inspect server history before retrying: %w", err)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && (resp.StatusCode != http.StatusConflict || path != "attempts") &&
		(private || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return &apiError{resp.StatusCode, fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	// net/http decodes gzip only when it added Accept-Encoding itself.
	if encoding := resp.Header.Get("Content-Encoding"); encoding == "gzip" || encoding == "deflate" {
		decoded, err := decompressHTTP(resp.Body, encoding)
		if err != nil {
			if private {
				err = errors.New("invalid compressed API response")
			}
			if !readOnly {
				return fmt.Errorf("submission outcome unknown; invalid server response: %w", err)
			}
			return err
		}
		defer decoded.Close()
		resp.Body = decoded
	}
	if resp.StatusCode != http.StatusOK {
		d := json.NewDecoder(resp.Body)
		if resp.StatusCode == 409 && path == "attempts" {
			var a attemptInfo
			if err := d.Decode(&a); err != nil || a.ID == "" || a.SessionID == "" {
				return errors.New("HTTP 409: session attempt conflict")
			}
			when := a.SessionTime
			if t, err := time.Parse(time.RFC3339, when); err == nil {
				format := "2006-01-02T15:04Z07:00"
				if t.Second() != 0 {
					format = time.RFC3339
				}
				when = t.Format(format)
			} else {
				return errors.New("HTTP 409: session attempt conflict")
			}
			return fmt.Errorf("A session for the requested session_time already exists (session_id=%s, attempt_id=%s, session_time=%s)\nhint: use `digdag-go retry %s --latest-revision --all` to run the session again", a.SessionID, a.ID, when, a.ID)
		}
		var api apiError
		if err := d.Decode(&api); err == nil && api.Message != "" {
			for _, value := range c.headers {
				if value != "" && strings.Contains(api.Message, value) {
					return &apiError{resp.StatusCode, fmt.Sprintf("HTTP %d", resp.StatusCode)}
				}
			}
			api.Status = resp.StatusCode
			return fmt.Errorf("HTTP %d: %w", resp.StatusCode, &api)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if consume, ok := out.(func(io.Reader) error); ok {
		return consume(resp.Body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		if private {
			err = errors.New("cannot unmarshal API response")
		}
		if !readOnly {
			return fmt.Errorf("submission outcome unknown; invalid server response: %w", err)
		}
		return err
	}
	return nil
}
func (c client) get(path string, out any) error { return c.call(http.MethodGet, path, nil, "", out) }

func (c client) post(path string, input, out any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return c.call(http.MethodPost, path, data, "application/json", out)
}

var errProjectNotFound = errors.New("project not found")

func (c client) project(name string) (projectInfo, error) {
	var res struct {
		Projects []projectInfo `json:"projects"`
	}
	if err := c.get("projects?name="+url.QueryEscape(name), &res); err != nil {
		return projectInfo{}, err
	}
	for _, p := range res.Projects {
		if p.Name == name && p.ID != "" {
			return p, nil
		}
	}
	return projectInfo{}, fmt.Errorf("%w: %s", errProjectNotFound, name)
}
func (c client) workflow(project id, name, revision string) (id, error) {
	q := url.Values{"name": {name}}
	if revision != "" {
		q.Set("revision", revision)
	}
	var res struct {
		Workflows []ref `json:"workflows"`
	}
	if err := c.get("projects/"+string(project)+"/workflows?"+q.Encode(), &res); err != nil {
		return "", err
	}
	for _, w := range res.Workflows {
		if w.Name == name && w.ID != "" {
			return w.ID, nil
		}
	}
	return "", fmt.Errorf("workflow not found: %s", name)
}

func (c client) sessionTime(flow id, arg string) (time.Time, error) {
	q := url.Values{}
	switch arg {
	case "now", "hourly", "daily":
		q.Set("session_time", now().Format(time.RFC3339))
		if arg == "hourly" {
			q.Set("mode", "hour")
		}
		if arg == "daily" {
			q.Set("mode", "day")
		}
	default:
		layout := time.DateTime
		if len(arg) == 10 {
			layout = time.DateOnly
		}
		t, err := time.Parse(layout, arg)
		if err != nil || arg != t.Format(layout) {
			return time.Time{}, errors.New(`--session must be hourly, daily, now or "yyyy-MM-dd[ HH:mm:ss]"`)
		}
		q.Set("session_time", t.Format("2006-01-02T15:04:05"))
	}
	var res struct {
		Time time.Time `json:"sessionTime"`
	}
	if err := c.get("workflows/"+string(flow)+"/truncated_session_time?"+q.Encode(), &res); err != nil {
		return time.Time{}, err
	}
	if res.Time.IsZero() {
		return time.Time{}, errors.New("server did not return a session time")
	}
	return res.Time.UTC(), nil
}

func (o Command) submit(c client, req request) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var a attemptInfo
	if err := c.call(http.MethodPut, "attempts", data, "application/json", &a); err != nil {
		return err
	}
	if a.ID == "" || a.SessionID == "" {
		return errors.New("submission outcome unknown: missing attempt or session id")
	}
	if o.Format == "java" {
		if err := printAttemptHeader(os.Stdout, &a, "Started a session attempt:\n"); err != nil {
			return fmt.Errorf("attempt %s submitted but receipt unavailable: %w", a.ID, err)
		}
		if _, err := fmt.Println(); err != nil {
			return err
		}
		_, err := fmt.Fprintf(os.Stderr, "* Use `digdag-go session %s` to show session status.\n* Use `digdag-go task %s` and `digdag-go log %s` to show task status and logs.\n", a.SessionID, a.ID, a.ID)
		return err
	}
	name := ""
	if a.RetryName != nil {
		name = *a.RetryName
	}
	fmt.Printf("Started a session attempt:\n  session id: %s\n  attempt id: %s\n  uuid: %s\n  project: %s\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  created at: %s\n", a.SessionID, a.ID, a.SessionUUID, a.Project.Name, a.Workflow.Name, a.SessionTime, name, a.CreatedAt.Format(time.RFC3339))
	return nil
}

func (o Command) start(c client, project, flow string, params *config.Object) error {
	p, err := c.project(project)
	if err != nil {
		return err
	}
	wid, err := c.workflow(p.ID, flow, o.Revision)
	if err != nil {
		return err
	}
	t, err := c.sessionTime(wid, o.Session)
	if err != nil {
		return err
	}
	req := request{WorkflowID: wid, SessionTime: apiInstant{&t}, Params: params}
	if o.Name != "" {
		req.RetryName = &o.Name
	}
	if o.DryRun {
		if o.Format == "java" {
			text, err := config.OperatorJSON(params)
			if err != nil {
				return err
			}
			// Java previews the request Instant, not a stored session with its workflow offset.
			if _, err := fmt.Printf("Session attempt:\n  session id: (dry run)\n  attempt id: (dry run)\n  uuid: (dry run)\n  project: %s\n  workflow: %s\n  session time: %s\n  retry attempt name: %s\n  params: %s\n\n",
				project, flow, historyTime(&t), o.Name, text); err != nil {
				return err
			}
			_, err = fmt.Fprintln(os.Stderr, "Session attempt is not started.")
			return err
		}
		fmt.Printf("Session attempt (dry run):\n  project: %s\n  workflow: %s\n  session time: %s\n", project, flow, t.Format(time.RFC3339))
		return nil
	}
	return o.submit(c, req)
}
func (o Command) retry(c client, key string, params *config.Object) error {
	var source attemptInfo
	if err := c.get("attempts/"+key, &source); err != nil {
		return err
	}
	if source.ID != id(key) || source.Params == nil || source.Workflow.ID == "" {
		return errors.New("invalid source attempt or non-stored workflow")
	}
	wid := source.Workflow.ID
	if !o.Keep {
		var err error
		wid, err = c.workflow(source.Project.ID, source.Workflow.Name, o.Revision)
		if err != nil {
			return err
		}
	}
	t, err := time.Parse(time.RFC3339, source.SessionTime)
	if err != nil {
		return err
	}
	if o.Name == "" {
		o.Name = uuid()
	}
	t = t.UTC()
	req := request{WorkflowID: wid, SessionTime: apiInstant{&t}, RetryName: &o.Name, Params: config.Merge(source.Params, params)}
	if !o.All {
		req.Resume = &resume{AttemptID: source.ID, Mode: "failed"}
		if o.From != "" {
			req.Resume.Mode = "from"
			req.Resume.From = o.From
		}
	}
	if o.DryRun {
		var plan retryPreview
		if err := c.post(retryPreviewPath, req, &plan); err != nil {
			return fmt.Errorf("retry preview: %w", err)
		}
		if plan.WorkflowID != wid || plan.Candidates == nil || o.All && plan.Mode != "all" ||
			req.Resume != nil && (plan.SourceAttemptID != source.ID || plan.Mode != req.Resume.Mode || plan.From != req.Resume.From) {
			return errors.New("invalid retry preview response")
		}
		return json.NewEncoder(os.Stdout).Encode(plan)
	}
	return o.submit(c, req)
}

// secrets follows Secrets.clientMain: one request per key, confirmations on
// stderr and keys (never values) on stdout.
func (o Command) secrets(c client, name string) error {
	p, err := c.project(name)
	if err != nil {
		return err
	}
	var set []Secret
	var del []string
	if o.ReadSecrets != nil {
		set, del, err = o.ReadSecrets()
		if err != nil {
			return err
		}
	}
	base := "projects/" + string(p.ID) + "/secrets"
	confirm := func(res secretInfo, key, verb string) error {
		if res.Key != key {
			return errors.New("invalid secret response")
		}
		fmt.Fprintf(os.Stderr, "Secret '%s' %s\n", key, verb)
		return nil
	}
	switch {
	case len(del) > 0:
		for _, key := range del {
			var res secretInfo
			if err := c.call(http.MethodDelete, base+"/"+url.PathEscape(key), nil, "", &res); err != nil {
				return err
			}
			if err := confirm(res, key, "deleted"); err != nil {
				return err
			}
		}
	case len(set) > 0:
		for _, s := range set {
			data, err := json.Marshal(map[string]string{"value": s.Value})
			if err != nil {
				return err
			}
			var res secretInfo
			if err := c.call(http.MethodPut, base+"/"+url.PathEscape(s.Key), data, "application/json", &res); err != nil {
				return err
			}
			if err := confirm(res, s.Key, "set"); err != nil {
				return err
			}
		}
	default:
		var list struct {
			Secrets []secretKey `json:"secrets"`
		}
		if err := c.get(base, &list); err != nil {
			return err
		}
		for _, s := range list.Secrets {
			fmt.Println(s.Key)
		}
	}
	return nil
}

// delete follows Delete.java: show the project, confirm on stdin unless
// --force, then delete by ID. Only "y" or "yes" confirms; EOF cancels.
func (o Command) delete(c client, name string) error {
	p, err := c.project(name)
	if err != nil {
		return err
	}
	const layout = "2006-01-02 15:04:05 -0700" // TimeUtil, in the local zone
	fmt.Printf("Project:\n  id: %s\n  name: %s\n  latest revision: %s\n  created at: %s\n  last updated at: %s\n",
		p.ID, p.Name, p.Revision, p.CreatedAt.Local().Format(layout), p.UpdatedAt.Local().Format(layout))
	if !o.Force {
		fmt.Fprint(os.Stderr, "Are you sure you want to delete this project? [y/N]: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("reading deletion confirmation: %w", err)
		}
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			return errors.New("canceled.")
		}
	}
	var res projectInfo
	if err := c.call(http.MethodDelete, "projects/"+string(p.ID), nil, "", &res); err != nil {
		return err
	}
	if res.ID != p.ID {
		return errors.New("deletion outcome unknown: unexpected project ID")
	}
	fmt.Fprintf(os.Stderr, "Project '%s' is deleted.\n", name)
	return nil
}

func exactlyOne(a, b, c bool) bool { return a && !b && !c || !a && b && !c || !a && !b && c }

func (o Command) listQuery(action string, args []string) (url.Values, error) {
	q := url.Values{}
	if o.LastID != "" {
		bits := 63
		if action == "projects" {
			bits = 31
		}
		if _, err := strconv.ParseUint(o.LastID, 10, bits); err != nil {
			return nil, errors.New("invalid --last-id")
		}
		q.Set("last_id", o.LastID)
	}
	if o.Count != "" {
		if _, err := strconv.ParseUint(o.Count, 10, 31); err != nil {
			return nil, errors.New("invalid --count")
		}
		q.Set("count", o.Count)
	}
	if o.Order != "" {
		if o.Order != "asc" && o.Order != "desc" {
			return nil, errors.New("--order expects asc or desc")
		}
		q.Set("order", o.Order)
	}
	if o.PageSize != "" {
		if _, err := strconv.ParseUint(o.PageSize, 10, 31); err != nil {
			return nil, errors.New("invalid --page-size")
		}
		// ShowSession uses the site-wide client's cursor-only overload.
		if action != "sessions" || len(args) > 0 {
			q.Set("page_size", o.PageSize)
		}
	}
	if o.Name != "" {
		q.Set("name_pattern", o.Name)
	}
	switch action {
	case "projects":
		if len(args) > 1 {
			return nil, errors.New("projects takes at most one project name")
		}
		if len(args) == 1 {
			clear(q)
			q.Set("name", args[0])
		}
	case "workflows", "sessions":
		if len(args) > 2 {
			return nil, fmt.Errorf("%s takes at most PROJECT WORKFLOW", action)
		}
		if action == "workflows" {
			if len(args) != 0 {
				// A project's workflow list is not a global search page.
				clear(q)
			} else if o.Revision != "" {
				return nil, errors.New("--revision requires a project name")
			}
			if o.Revision != "" {
				q.Set("revision", o.Revision)
			}
			if len(args) == 2 {
				q.Set("name", args[1])
			}
		} else if len(args) == 2 {
			q.Set("workflow", args[1])
		}
	case "attempts":
		if len(args) > 1 {
			return nil, errors.New("attempts takes at most one session ID")
		}
		if len(args) == 1 {
			if n, err := strconv.ParseInt(args[0], 10, 64); err != nil || n <= 0 {
				return nil, errors.New("expected a positive session ID")
			}
		} else if o.IncludeRetried {
			q.Set("include_retried", "true")
		}
	}
	return q, nil
}

func (o Command) Execute(action string, args []string, settings config.Settings) error {
	if o.Format != "" && (action == "start" || action == "retry") {
		if action == "retry" && o.DryRun {
			return errors.New("retry --dry-run always prints JSON; omit --format")
		}
		if o.Format != "java" {
			return errors.New("--format expects java for start and retry")
		}
	} else if o.Format != "" && o.Format != "json" && o.Format != "java" {
		return errors.New("--format expects json or java")
	}
	var q url.Values
	switch action {
	case "version":
		// Like Java's Version command, ignore positional arguments.
	case "attempt", "task", "tasks", "retry", "kill", "log":
		if action == "log" {
			if len(args) < 1 || len(args) > 2 {
				return errors.New("log requires an attempt ID and an optional task prefix")
			}
		} else if len(args) != 1 {
			return fmt.Errorf("%s requires one ID", action)
		}
		n, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || n <= 0 {
			return errors.New("expected a positive ID")
		}
	case "archive":
		if len(args) != 0 {
			return errors.New("archive does not take arguments")
		}
		return createArchive(o.ProjectDir, o.Output, o.CopyOutgoingSymlinks, settings.PrivateFiles)
	case "upload":
		if len(args) != 2 {
			return errors.New("upload requires ARCHIVE PROJECT")
		}
	case "push", "download", "revisions":
		if len(args) != 1 {
			return fmt.Errorf("%s requires a project name", action)
		}
	case "projects", "workflows", "sessions", "attempts":
		var err error
		q, err = o.listQuery(action, args)
		if err != nil {
			return err
		}
	case "start":
		if len(args) != 2 || o.Session == "" {
			return errors.New("start requires PROJECT WORKFLOW --session TIME")
		}
	case "enable", "disable", "reschedule", "backfill":
		if len(args) < 1 || len(args) > 2 {
			return fmt.Errorf("%s requires a schedule ID or project and workflow", action)
		}
		if err := o.validateSchedule(action, args); err != nil {
			return err
		}
	case "schedules":
		if len(args) != 0 {
			return fmt.Errorf("%s does not take arguments", action)
		}
	case "secrets":
		if len(args) != 1 {
			return errors.New("secrets requires --project NAME")
		}
	case "delete":
		if len(args) != 1 {
			return errors.New("delete requires a project name")
		}
	default:
		return fmt.Errorf("unsupported client command: %s", action)
	}
	if action == "retry" {
		if !exactlyOne(o.Keep, o.Latest, o.Revision != "") {
			return errors.New("choose one of --keep-revision, --latest-revision or --revision NAME")
		}
		if !exactlyOne(o.All, o.Resume, o.From != "") {
			return errors.New("choose one of --all, --resume or --resume-from +NAME")
		}
	}
	base, headers, err := settings.ClientTarget()
	if err != nil {
		return err
	}
	c := client{base, headers}
	if action == "version" {
		return c.showVersion()
	}
	if strings.HasPrefix(base, "https://") {
		if headers["Authorization"] == "" {
			return errors.New("HTTPS API commands require Authorization; configure client.http.headers.Authorization or --basic-auth")
		}
		// Never delegate project or task data to a second origin.
		settings.DisableDirectDownload = true
	}
	if !settings.DisableVersionCheck {
		if err := c.checkVersion(settings.VersionCheckMode); err != nil {
			return err
		}
	}
	path := action
	var projectID id
	switch action {
	case "log":
		return o.logs(c, args, settings.DisableDirectDownload, os.Stdout)
	case "schedules", "enable", "disable", "reschedule", "backfill":
		return o.schedules(c, action, args)
	case "push":
		data, err := packProject(o.ProjectDir, o.CopyOutgoingSymlinks, settings.PrivateFiles)
		if err != nil {
			return err
		}
		return o.publish(c, args[0], data)
	case "upload":
		data, err := readArchive(args[0])
		if err != nil {
			return err
		}
		return o.publish(c, args[1], data)
	case "download":
		return o.download(c, args[0], settings.DisableDirectDownload)
	case "secrets":
		return o.secrets(c, args[0])
	case "delete":
		return o.delete(c, args[0])
	case "start":
		return o.start(c, args[0], args[1], settings.Params)
	case "retry":
		return o.retry(c, args[0], settings.Params)
	case "kill":
		var before attemptInfo
		if err := c.post("attempts/"+args[0]+"/kill", struct{}{}, &before); err != nil {
			return err
		}
		if before.ID.number() != id(args[0]).number() {
			return errors.New("cancellation outcome unknown: unexpected attempt ID")
		}
		fmt.Println("Kill requested for session attempt", before.ID)
		return nil
	case "workflows", "revisions", "sessions":
		if len(args) == 0 {
			break
		}
		if action == "sessions" && len(args) == 1 {
			if n, err := strconv.ParseUint(args[0], 10, 64); err == nil {
				path = "sessions/" + strconv.FormatUint(n, 10)
				q = nil
				break
			}
		}
		p, err := c.project(args[0])
		if err != nil {
			if action == "workflows" && o.Format == "java" && errors.Is(err, errProjectNotFound) {
				return fmt.Errorf("Resource not found: %w", err)
			}
			return err
		}
		projectID = p.ID
		path = "projects/" + string(projectID) + "/" + action
		if action == "revisions" && o.Name != "" {
			q = url.Values{"name": {o.Name}}
		}
	case "attempt":
		path = "attempts/" + args[0]
	case "tasks", "task":
		path = "attempts/" + args[0] + "/tasks"
	case "attempts":
		if len(args) == 1 {
			path = "sessions/" + args[0] + "/attempts"
		}
	}
	if len(q) != 0 {
		path += "?" + q.Encode()
	}
	if (action == "projects" || action == "workflows") && q.Has("name") {
		// A named lookup returns a singleton collection on the wire. Keep
		// the complete definition (including ordered config) for JSON output.
		var list map[string][]json.RawMessage
		if err := c.get(path, &list); err != nil {
			return err
		}
		rows := list[action]
		if len(rows) == 0 {
			if action == "projects" {
				return fmt.Errorf("Project '%s' does not exist.", q.Get("name"))
			}
			if o.Format == "java" {
				revision := "the latest revision"
				if o.Revision != "" {
					revision = "revision = " + o.Revision
				}
				return fmt.Errorf("Resource not found: workflow not found in %s of project id = %s: %s", revision, projectID, q.Get("name"))
			}
			return fmt.Errorf("workflow not found: %s", q.Get("name"))
		}
		var row ref
		if len(rows) != 1 || json.Unmarshal(rows[0], &row) != nil || row.ID == "" || row.Name != q.Get("name") {
			return fmt.Errorf("invalid %s lookup response", action)
		}
		if o.Format == "java" {
			if action == "projects" {
				var p projectInfo
				if json.Unmarshal(rows[0], &p) != nil {
					return errors.New("invalid project response")
				}
				return printProjects(os.Stdout, []projectInfo{p})
			}
			var workflow struct{ Config *config.Object }
			if json.Unmarshal(rows[0], &workflow) != nil || workflow.Config == nil {
				return errors.New("invalid workflow response")
			}
			text, err := config.WorkflowYAML(workflow.Config)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(os.Stdout, text)
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(rows[0])
	}
	if o.Format == "java" {
		switch action {
		case "projects":
			var page struct{ Projects []projectInfo }
			if err := c.get(path, &page); err != nil {
				return err
			}
			return printProjects(os.Stdout, page.Projects)
		case "workflows":
			return c.javaWorkflows(os.Stdout, path, args)
		}
		return c.javaHistory(os.Stdout, action, path, args)
	}
	var result json.RawMessage
	if err := c.get(path, &result); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
