package server

import (
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

type ref struct {
	ID   id     `json:"id"`
	Name string `json:"name"`
}

// A deleted project keeps its ID, revisions, definitions, secrets and
// history, like Java's soft delete. Only the name and schedules go away.
type project struct {
	ref
	revisions []*revision
	secrets   map[string][]byte
	schedules map[string]*scheduled
	deletedAt *time.Time
}

type projectInfo struct {
	ref
	Revision    string     `json:"revision"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	DeletedAt   *time.Time `json:"deletedAt"`
	ArchiveType string     `json:"archiveType"`
	ArchiveMD5  []byte     `json:"archiveMd5"`
}

type revision struct {
	Revision    string    `json:"revision"`
	CreatedAt   time.Time `json:"createdAt"`
	ArchiveType string    `json:"archiveType"`
	ArchiveMD5  []byte    `json:"archiveMd5"`
	UserInfo    struct{}  `json:"userInfo"`
	ordinal     int64
	data        []byte
	defaults    *config.Object
	flows       []*definition
	strictZones bool
}

type definition struct {
	ref
	Project  ref            `json:"project"`
	Revision string         `json:"revision"`
	Timezone string         `json:"timezone"`
	Config   *config.Object `json:"config"`
	flow     workflow.Workflow
	archive  *revision
}

func (p *project) revision(name string) *revision {
	for i := len(p.revisions) - 1; i >= 0; i-- {
		if name == "" || p.revisions[i].Revision == name {
			return p.revisions[i]
		}
	}
	return nil
}
func (p *project) info() projectInfo {
	r := p.revision("")
	return projectInfo{p.ref, r.Revision, p.revisions[0].CreatedAt, r.CreatedAt, nil, r.ArchiveType, r.ArchiveMD5}
}

// liveProject is ensureNotDeletedProject for project-scoped APIs.
func (s *server) liveProject(key string) (*project, error) {
	p := get(s.projects, key)
	if p == nil {
		return nil, missing("project id=" + key)
	}
	return p.ensureNotDeleted()
}

func (p *project) ensureNotDeleted() (*project, error) {
	if p.deletedAt != nil {
		return nil, &apiError{404, fmt.Sprintf("Project id=%s is already deleted at %s", p.ID, p.deletedAt.Format(time.RFC3339))}
	}
	return p, nil
}

// deleteProject follows ProjectControl.deleteProject: it returns the project
// as it was before deletion. Running attempts and reserved backfills finish.
func (s *server) deleteProject(r *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.liveProject(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	info := p.info()
	v := &deletion{Project: p.ID, At: now()}
	if err := s.journal.commit(change{ProjectDeleted: v}); err != nil {
		return nil, err
	}
	s.removeProject(p, v.At)
	return info, nil
}

// removeProject frees the name for a new project with a new ID. Schedule
// IDs, like project IDs, are never reused.
func (s *server) removeProject(p *project, at time.Time) {
	p.deletedAt = &at
	delete(s.byName, p.Name)
	for _, row := range p.schedules {
		s.dropSchedule(row)
	}
	p.schedules = nil
}

func (s *server) upload(req *http.Request) (any, error) {
	q, err := lookupQuery(req)
	if err != nil {
		return nil, err
	}
	name, label := q.Get("project"), q.Get("revision")
	if !workflow.ValidProjectName(name) || !workflow.ValidIdentifier(label) {
		return nil, errors.New("expected a valid project and revision")
	}
	options, err := publicationOptions(q)
	if err != nil {
		return nil, err
	}
	if kind, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type")); kind != "application/gzip" {
		return nil, &apiError{415, "expected application/gzip"}
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	limit := s.archiveLimit()
	if int64(len(data)) > limit {
		return nil, errArchiveLimit
	}
	dir, err := workspaceLimit(data, limit)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	flows, err := workflow.LoadProject(dir)
	if err != nil {
		return nil, err
	}
	if len(flows) == 0 {
		return nil, errors.New("project contains no top-level workflows")
	}
	if err := options.validate(flows); err != nil {
		return nil, err
	}
	record := &published{Project: name, Revision: label, Created: now(), Archive: data, StrictZones: true}
	if s.archiveStore != nil {
		record.ArchiveType = s.archiveKind
		record.ArchivePath = archiveObjectKey(s.archivePath, name, label)
		sum := md5.Sum(data) // Same digest the revision API already reports.
		record.ArchiveMD5 = sum[:]
		if err := s.archiveStore.put(record.ArchivePath, data); err != nil {
			// A valid project can fail at storage. The object may already
			// exist, but no revision has been published.
			return nil, &apiError{http.StatusInternalServerError, "Failed to upload archive to remote storage"}
		}
		// History keeps the object key and digest. The bytes stay in memory
		// for this process and are fetched again after a restart.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.publish(record, flows, options)
	if err != nil {
		return nil, err
	}
	return p.info(), nil
}

// Both publication paths hold mu through the commit of the definitions
// and every replacement timer. A failed commit fences this process.
func (s *server) publish(v *published, flows []workflow.Workflow, options publication) (*project, error) {
	p, r, err := s.addRevision(v, flows)
	if err != nil {
		return nil, err
	}
	if err := s.publishSchedules(p, r, options, nil); err != nil {
		return nil, err
	}
	if s.journal.store != nil {
		v.Schedules = make([]cursor, 0, len(p.schedules))
		for _, d := range r.flows {
			if row := p.schedules[d.Name]; row != nil {
				v.Schedules = append(v.Schedules, *row.cursor())
			}
		}
		record := v
		if v.ArchiveType != "" {
			copied := *v
			copied.Archive = nil
			record = &copied
		}
		if err := s.journal.commit(change{Revision: record}); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (s *server) addRevision(v *published, flows []workflow.Workflow) (*project, *revision, error) {
	name, label := v.Project, v.Revision
	p := s.byName[name]
	if p == nil {
		p = &project{ref: ref{nextID(len(s.projects)), name}, secrets: make(map[string][]byte)}
		s.projects = append(s.projects, p)
		s.byName[name] = p
	} else if v.Local == nil && p.revision(label) != nil {
		return nil, nil, &apiError{409, fmt.Sprintf("Resource already exists: revision=%s in project id=%s", label, p.ID)}
	}
	s.revisionCount++
	r := &revision{Revision: label, CreatedAt: v.Created, ArchiveType: "none", ordinal: s.revisionCount, strictZones: v.StrictZones}
	if v.Local != nil {
		r.defaults = v.Local.Defaults
	} else {
		sum := md5.Sum(v.Archive) // Digest of the original gzip bytes, not an authenticator.
		r.ArchiveType, r.ArchiveMD5, r.data = "db", sum[:], v.Archive
		if v.ArchiveType != "" {
			r.ArchiveType = v.ArchiveType
		}
	}
	for _, flow := range flows {
		d := &definition{ref: ref{nextID(len(s.definitions)), flow.Name}, Project: p.ref, Revision: label, Timezone: flow.Location.String(), Config: flow.Config, flow: flow, archive: r}
		r.flows = append(r.flows, d)
		s.definitions = append(s.definitions, d)
	}
	p.revisions = append(p.revisions, r)
	return p, r, nil
}

func (s *server) listProjects(_ string, q url.Values) (any, error) {
	start, err := pageOffset(q, len(s.projects), 32, false)
	if err != nil {
		return nil, err
	}
	limit, err := pageSize(q, "count", 0)
	if err != nil {
		return nil, err
	}
	rows := []projectInfo{}
	if q.Has("name") {
		if p := s.byName[q.Get("name")]; p != nil {
			rows = append(rows, p.info())
		}
	} else {
		pattern := q.Get("name_pattern")
		for i := start; i < len(s.projects) && len(rows) < limit; i++ {
			if p := s.projects[i]; p.deletedAt == nil && strings.Contains(p.Name, pattern) {
				rows = append(rows, p.info())
			}
		}
	}
	return map[string]any{"projects": rows}, nil
}
func (s *server) projectInfo(r *http.Request) (any, error) {
	p, err := s.liveProject(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return p.info(), nil
}
func (s *server) revisions(key string, q url.Values) (any, error) {
	// The deprecated cursor is site-wide, not the position in p.revisions.
	last, err := queryNumber(q, "last_id", 32, s.revisionCount+1)
	if err != nil {
		return nil, err
	}
	p, err := s.liveProject(key)
	if err != nil {
		return nil, err
	}
	rows := []*revision{}
	if name := q.Get("name"); name != "" {
		if rev := p.revision(name); rev != nil {
			rows = append(rows, rev)
		}
	} else if !q.Has("name") {
		for i := len(p.revisions) - 1; i >= 0 && len(rows) < 100; i-- {
			if rev := p.revisions[i]; rev.ordinal < last {
				rows = append(rows, rev)
			}
		}
	}
	return map[string]any{"revisions": rows}, nil
}

// Only an omitted revision selects the latest publication. An explicitly
// empty label must not silently select a different workflow.
func (p *project) selectedRevision(q url.Values) *revision {
	name := q.Get("revision")
	if name == "" && q.Has("revision") {
		return nil
	}
	return p.revision(name)
}

func (s *server) resolve(key string, q url.Values) (*revision, error) {
	p, err := s.liveProject(key)
	if err != nil {
		return nil, err
	}
	rev := p.selectedRevision(q)
	if rev == nil {
		name := q.Get("revision")
		return nil, missing(fmt.Sprintf("revision name=%s in project id=%s", name, p.ID))
	}
	return rev, nil
}
func (s *server) archive(key string, q url.Values) (any, error) {
	rev, err := s.resolve(key, q)
	if err != nil {
		return nil, err
	}
	if rev.ArchiveType == "none" {
		return nil, &apiError{404, "Archive is not stored"}
	}
	return rev.data, nil
}

func (rev *revision) workflow(name string) *definition {
	for _, d := range rev.flows {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func (s *server) workflows(key string, q url.Values) (any, error) {
	rev, err := s.resolve(key, q)
	if err != nil {
		return nil, err
	}
	rows := rev.flows
	if q.Has("name") {
		rows = nil
		if d := rev.workflow(q.Get("name")); d != nil {
			rows = []*definition{d}
		}
	}
	if rows == nil {
		rows = []*definition{}
	}
	return map[string]any{"workflows": rows}, nil
}

// ServeMux cleans paths before dispatch. Reject empty segments and keep
// dot segments as literal names instead of redirecting to another resource.
func prepareLookupPath(u *url.URL) bool {
	if !strings.Contains(u.Path, "//") && !strings.Contains(u.Path, "/.") {
		return true
	}
	if !strings.HasPrefix(u.Path, "/api/project/") && !strings.HasPrefix(u.Path, "/api/workflow/") &&
		!(strings.HasPrefix(u.Path, "/api/projects/") && strings.Contains(u.Path, "/workflow")) {
		return true
	}
	path := u.EscapedPath()
	if strings.Contains(path, "//") {
		return false
	}
	if strings.Contains(path, "/.") {
		u.RawPath = strings.ReplaceAll(path, "/.", "/%2E")
	}
	return true
}

// JAX-RS treats semicolons in query values as data, not separators.
func lookupQuery(r *http.Request) (url.Values, error) {
	q, err := url.ParseQuery(strings.ReplaceAll(r.URL.RawQuery, ";", "%3B"))
	if err != nil {
		return nil, &apiError{Status: 400}
	}
	return q, nil
}

func (s *server) projectByName(name string) (*project, error) {
	p := s.byName[name]
	if p == nil {
		return nil, missing("project name=" + name)
	}
	return p, nil
}

func (s *server) namedProject(r *http.Request) (any, error) {
	q, err := lookupQuery(r)
	if err != nil {
		return nil, err
	}
	if !q.Has("name") {
		return nil, errors.New("name= is required")
	}
	p, err := s.projectByName(q.Get("name"))
	if err != nil {
		return nil, err
	}
	return p.info(), nil
}

// Only a literal semicolon starts a JAX-RS matrix parameter.
func pathSegment(raw string) string {
	value, _, _ := strings.Cut(raw, ";")
	decoded, _ := url.PathUnescape(value) // EscapedPath always returns valid escapes.
	return decoded
}

// The path form and both legacy query forms return one definition, never
// a collection. Bind the path before validating required query parameters.
func (s *server) namedWorkflow(r *http.Request) (any, error) {
	q, err := lookupQuery(r)
	if err != nil {
		return nil, err
	}
	key, name := r.PathValue("id"), r.PathValue("name")
	if !utf8.ValidString(name) {
		return nil, &apiError{Status: 400}
	}
	// Bind a single name segment. Escaped %2F and %3B are name data.
	if strings.ContainsAny(name, ";/") {
		parts := strings.SplitN(r.URL.EscapedPath(), "/", 7)
		if len(parts) != 6 { // /api/projects/{id}/workflows/{name}
			return nil, &apiError{Status: 404}
		}
		name = pathSegment(parts[5])
		if name == "" {
			return nil, &apiError{Status: 404}
		}
	}
	if key == "" && !q.Has("project") {
		return nil, errors.New("project= is required")
	}
	if name == "" {
		if !q.Has("name") {
			return nil, errors.New("name= is required")
		}
		name = q.Get("name")
	}

	var p *project
	if key == "" {
		p, err = s.projectByName(q.Get("project"))
	} else {
		p, err = s.liveProject(key)
	}
	if err != nil {
		return nil, err
	}
	rev := p.selectedRevision(q)
	if rev == nil {
		return nil, missing(fmt.Sprintf("revision name=%s in project id=%s", q.Get("revision"), p.ID))
	}
	d := rev.workflow(name)
	if d == nil {
		return nil, missing(fmt.Sprintf("workflow name=%s in revision id=%d", name, rev.ordinal))
	}
	return d, nil
}

func (s *server) listWorkflows(_ string, q url.Values) (any, error) {
	order := q.Get("order")
	start, err := pageOffset(q, len(s.definitions), 64, order == "desc")
	if err != nil {
		return nil, err
	}
	limit, err := pageSize(q, "count", 0)
	if err != nil {
		return nil, err
	}
	if q.Has("order") && order != "asc" && order != "desc" {
		return nil, errors.New("parameter 'order' must be either 'asc' or 'desc'")
	}
	step := 1
	if order == "desc" {
		start--
		step = -1
	}
	pattern := q.Get("name_pattern")
	searchProject := strings.EqualFold(q.Get("search_project_name"), "true")
	rows := []*definition{}
	// Keep the original ID order even when projects publish in turn. Old
	// definitions, including those of deleted projects, remain addressable
	// by ID but do not consume page slots.
	for i := start; i >= 0 && i < len(s.definitions) && len(rows) < limit; i += step {
		d := s.definitions[i]
		if p := get(s.projects, string(d.Project.ID)); p.deletedAt != nil || d.archive != p.revision("") {
			continue
		}
		if strings.Contains(d.Name, pattern) || searchProject && strings.Contains(d.Project.Name, pattern) {
			rows = append(rows, d)
		}
	}
	return map[string]any{"workflows": rows}, nil
}
func (s *server) definition(r *http.Request) (any, error) {
	d := get(s.definitions, r.PathValue("id"))
	if d == nil {
		return nil, missing("workflow id=" + r.PathValue("id"))
	}
	return d, nil
}

// ZonedDateTime.truncatedTo truncates the wall clock, preferring the
// original offset if the result occurs twice. Elapsed minutes can cross
// a non-hour transition and land in the wrong hour.
func truncateWall(t time.Time, hour int) time.Time {
	wall := time.Date(t.Year(), t.Month(), t.Day(), hour, 0, 0, 0, time.UTC)
	_, offset := t.Zone()
	candidate := wall.Add(-time.Duration(offset) * time.Second).In(t.Location())
	if _, actual := candidate.Zone(); actual == offset {
		return candidate
	}
	return schedule.LocalTime(wall, t.Location())
}

func (s *server) truncateTime(r *http.Request) (any, error) {
	q, err := lookupQuery(r)
	if err != nil {
		return nil, err
	}
	// JAX-RS binds both typed arguments before looking up the workflow.
	mode := q.Get("mode")
	if q.Has("mode") {
		switch mode {
		case "hour", "day", "schedule", "next_schedule":
		default:
			return nil, &apiError{Status: 404}
		}
	}
	if !q.Has("session_time") {
		return nil, errors.New("session_time= is required")
	}
	input, err := schedule.ParseISOTime(q.Get("session_time"), schedule.WorkflowTime)
	if err != nil {
		return nil, &apiError{Status: 404}
	}
	d := get(s.definitions, r.PathValue("id"))
	if d == nil {
		return nil, missing("workflow id=" + r.PathValue("id"))
	}
	t := input.In(d.flow.Location)
	switch mode {
	case "hour":
		t = truncateWall(t, t.Hour())
	case "day":
		t = truncateWall(t, 0)
	case "schedule", "next_schedule":
		cal := d.flow.Schedule
		if cal == nil {
			return nil, fmt.Errorf("session_time_truncate=%s is set but schedule is not set to this workflow", mode)
		}
		if mode == "schedule" {
			t = cal.First(t).Time
		} else {
			t = cal.Next(t).Time
		}
	}
	return map[string]any{"project": d.Project, "revision": d.Revision, "timezone": d.Timezone, "sessionTime": t.Format(stamp)}, nil
}
