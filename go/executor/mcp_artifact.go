package main

// Artifact tools of the delegation server: artifact_save spools a file from the working area (walked component by
// component with openat O_NOFOLLOW, so no symlink can lead outside it; an absolute path must name the working area or
// its resolved spelling, or the run's temporary directory), artifact_list (own execution by default, paged) and artifact_get queue transfers.

import (
	"cmp"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fleet/contract"
	"io"
	mimetype "mime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

//go:embed mcp-mime.json
var mcpMimeJSON []byte

// Captured Python mimetypes table keeps the former adapter's defaults without host Python.
var mimeTable = func() (t struct {
	Encodings map[string]string `json:"encodings"`
	Suffixes  map[string]string `json:"suffixes"`
	Types     map[string]string `json:"types"`
}) {
	json.Unmarshal(mcpMimeJSON, &t)
	return t
}()

const notLink = "path must be a regular file inside your working area, not a link"

// refusal is a tool-level refusal (isError result), as opposed to a journal error.
type refusal string

func (r refusal) Error() string { return string(r) }

func extension(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	if i := strings.LastIndex(name, "."); i >= 0 && strings.Trim(name[:i], ".") != "" {
		return name[i:]
	}
	return ""
}

func mime(name string) string {
	path := name
	for {
		ext := extension(path)
		suffix, ok := mimeTable.Suffixes[strings.ToLower(ext)]
		if !ok || ext == "" {
			break
		}
		path = path[:len(path)-len(ext)] + suffix
	}
	ext := extension(path)
	if _, ok := mimeTable.Encodings[ext]; ok {
		ext = extension(path[:len(path)-len(ext)])
	}
	if t, ok := mimeTable.Types[strings.ToLower(ext)]; ok {
		return t
	}
	return "application/octet-stream"
}

// openInside opens workdir/parts... refusing any symlink component.
func openInside(workdir string, parts []string) (*os.File, error) {
	fd, err := unix.Open(workdir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, refusal(notLink)
	}
	for i, p := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC // O_NONBLOCK: a FIFO never blocks the open
		if i+1 < len(parts) {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, p, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, refusal(notLink)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), parts[len(parts)-1]), nil
}

// pathParts: the components of a slash path without empty and "." ones; nil when one is "..".
func pathParts(path string) []string {
	var parts []string
	for _, p := range strings.Split(path, "/") {
		if p == ".." {
			return nil
		}
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	return parts
}

// insideParts: an absolute path's components below the working area; nil when no leading part of it is the working
// area's directory. The leading part may spell the area any way that reaches the same directory (a root through a link,
// such as /var and /private/var on macOS, either way round; the configured, then the resolved spelling is compared first,
// other prefixes are compared by directory identity); the components below it are still opened one by one
// without following a link.
func insideParts(workdir string, parts []string) []string {
	below := func(w string) []string { // parts below the spelling w of the working area, or nil
		if wp := pathParts(w); len(wp) > 0 && len(parts) > len(wp) && slices.Equal(parts[:len(wp)], wp) {
			return parts[len(wp):]
		}
		return nil
	}
	if p := below(filepath.Clean(workdir)); p != nil { // as configured: no filesystem call
		return p
	}
	if r, err := filepath.EvalSymlinks(workdir); err == nil && below(r) != nil {
		return below(r)
	}
	root, err := os.Stat(workdir)
	if err != nil {
		return nil
	}
	for i := range parts {
		if st, err := os.Stat("/" + strings.Join(parts[:i], "/")); err == nil && os.SameFile(st, root) {
			return parts[i:]
		}
	}
	return nil
}

// artifactArgs: the arguments of artifact_save, artifact_list and artifact_get (mcp-tools.json); artifactCall admits
// only text and booleans, and a value passed on keeps its type.
type artifactArgs struct {
	Path        *string   `json:"path"`
	Text        *string   `json:"text"`
	Name        jsonValue `json:"name"`
	MediaType   jsonValue `json:"media_type"`
	Role        string    `json:"role"`
	Required    bool      `json:"required"`
	ArtifactId  jsonValue `json:"artifact_id"`
	ExecutionId string    `json:"execution_id"`
	TaskId      jsonValue `json:"task_id"`
	Scope       string    `json:"scope"`
	Cursor      jsonValue `json:"cursor"`
}

func artifactFile(ctx *delegationContext, path string) (*os.File, string, error) {
	if ctx.Workdir == nil {
		return nil, "", refusal("workdir")
	}
	workdir := *ctx.Workdir
	parts := pathParts(path)
	rooted := false // an absolute path not through the working area keeps its former meaning: below the working area
	if strings.HasPrefix(path, "/") && parts != nil {
		rooted = true
		// The run's own temporary directory (TMPDIR, run-tmp/<execution>) holds files the agent made for this turn; its
		// input folder (FLEET_INPUT_DIR) holds files Fleet handed it, a connection download (files_get) among them. Both
		// are saved from there as from the working area, so a file never has to be copied into the worktree first.
		roots := []string{}
		if ctx.TempDir != nil {
			roots = append(roots, *ctx.TempDir)
		}
		if in, ok := ctx.InputDir.V.(string); ok && in != "" {
			roots = append(roots, in)
		}
		if inside := insideParts(workdir, parts); inside != nil {
			parts, rooted = inside, false
		} else {
			for _, root := range roots {
				if inside := insideParts(root, parts); inside != nil {
					workdir, parts = root, inside
					break
				}
			}
		}
	}
	if len(parts) == 0 {
		return nil, "", refusal("path must be a file inside your working area")
	}
	f, err := openInside(workdir, parts)
	if err != nil && rooted {
		return nil, "", refusal("path must be a regular file inside your working area " + *ctx.Workdir + ", your temporary directory $TMPDIR or your input folder $FLEET_INPUT_DIR (relative to the working area, or absolute), not a link")
	}
	if err != nil {
		return nil, "", err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, "", err
	}
	if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, "", refusal("path must be a regular file with one link")
	}
	return f, strings.Join(parts, "/"), nil
}

func artifactSave(ctx *delegationContext, q artifactArgs, db dbExec) (any, error) {
	diagnostic := q.Role == contract.BlockedDiagnosticRole
	if q.Role != "" && (!diagnostic || q.Required) {
		return nil, refusal("role must be blocked-diagnostic and requires an optional artifact")
	}
	if diagnostic && str0(ctx.CommandId) == "" {
		return nil, refusal("blocked diagnostics require this run's native command")
	}
	if (q.Path == nil) == (q.Text == nil) {
		return nil, refusal("pass exactly one of path or text")
	}
	name, _ := valStr(q.Name)
	media, _ := valStr(q.MediaType)
	var input io.Reader
	if q.Text != nil {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(media) == "" {
			return nil, refusal("inline text requires name and media_type")
		}
		base, params, err := mimetype.ParseMediaType(media)
		if err != nil || base == "" || !strings.Contains(base, "/") {
			return nil, refusal("invalid media_type")
		}
		if charset, set := params["charset"]; set && !strings.EqualFold(charset, "utf-8") {
			return nil, refusal("inline text uses UTF-8")
		} else if !set && strings.HasPrefix(base, "text/") {
			media += "; charset=utf-8"
		}
		input = strings.NewReader(*q.Text)
	} else {
		file, pathName, err := artifactFile(ctx, *q.Path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		input = file
		if name == "" {
			name = pathName
		}
		if media == "" {
			media = mime(pathName)
		}
	}
	key := newID()
	if ctx.Spool == nil {
		return nil, refusal("spool")
	}
	spoolDir := *ctx.Spool
	spool := filepath.Join(spoolDir, key)
	if err := os.MkdirAll(spoolDir, 0o755); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(spool, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	queued := false
	defer func() {
		if !queued {
			os.Remove(spool)
		}
	}()
	_, err = io.Copy(out, input)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	body := M{"path": spool, "spool": true, "previews": !diagnostic, "name": name, "mediaType": media, "executionId": ctx.ExecutionId.V, "required": q.Required}
	if diagnostic {
		body["role"], body["commandId"] = q.Role, ctx.CommandId
	}
	if err := db.tx(func(x execer) error {
		if _, err := x.Exec("INSERT INTO transfers(id,kind,body,created_at) VALUES(?,'upload',?,?)", key, enc(body), nowMs()); err != nil {
			return err
		}
		if q.Required {
			execution, _ := ctx.execution()
			decl := contract.ArtifactDeclareRequest{HostId: str0(ctx.HostId), ExecutionId: execution, Name: name}
			return queueTo(x, contract.RouteArtifactsDeclare, decl)
		}
		return nil
	}); err != nil {
		return nil, dbe(err)
	}
	queued = true
	r, err := wait(db.DB, "transfers", key, 30, true)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return M{"artifactId": key, "state": "pending"}, nil
	}
	return r.Value, nil
}

// refuseRequired journals a required file that artifact_save refused, so that the run cannot end without it unnoticed
// (reportRefusedFiles), and tells the agent the name that settles it.
func refuseRequired(ctx *delegationContext, q artifactArgs, db dbExec, err error) error {
	why := notLink
	var rf refusal
	if errors.As(err, &rf) {
		why = string(rf)
	}
	file := filepath.Base(deref(q.Path))
	if slices.Contains([]string{".", "..", "/"}, file) {
		file = "" // inline text, or a path that names no file
	}
	name, _ := valStr(q.Name)
	if strings.TrimSpace(name) == "" {
		name = file
	}
	key, execution := newID(), ctx.ExecutionId.V
	if _, err := db.Exec("INSERT INTO transfers(id,kind,body,state,response,created_at) VALUES(?,'upload',?,'failed',?,?)", key,
		enc(M{"name": name, "path": file, "executionId": execution, "required": true, "hostRefusal": why}), enc(M{"state": "failed", "error": why}), nowMs()); err != nil {
		return dbe(err)
	}
	if name == "" {
		return refusal(why + "; the file is required: save it before the run ends, or the run fails")
	}
	return refusal(why + "; the file is required: save it under the name " + enc(name) + " before the run ends, or the run fails")
}

// reportRefusedFiles gives the outbox rows of an ending run for the required files that artifact_save refused: the
// declaration and the refusal of each file that no later save of the run supplied, and only the declaration of a file
// that an optional save supplied. A save supplies the file when it has the refused name or the same file name in any
// folder; a refusal that named nothing takes any save.
func reportRefusedFiles(db *sql.DB, host, execution string) (func(execer) error, error) {
	rows, err := db.Query("SELECT id,body FROM transfers WHERE kind='upload' AND json_extract(body,'$.executionId')=? ORDER BY rowid", execution)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type file struct{ id, name, path, why string }
	var open []file
	var declare []string
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		job := readJob(body)
		if job.Role != "" || job.DerivedFrom != "" {
			continue
		}
		before := len(open)
		open = slices.DeleteFunc(open, func(f file) bool {
			return f.name == "" || job.Name == f.name || f.path != "" && filepath.Base(job.Name) == f.path
		})
		if job.HostRefusal != "" {
			open = append(open, file{id, job.Name, job.Path, job.HostRefusal})
		} else if len(open) < before && !job.Required {
			declare = append(declare, job.Name)
		}
	}
	return func(x execer) error {
		for _, f := range open {
			declare = append(declare, cmp.Or(f.name, "artifact"))
		}
		for _, name := range declare {
			if err := queueTo(x, contract.RouteArtifactsDeclare, contract.ArtifactDeclareRequest{HostId: host, ExecutionId: execution, Name: name}); err != nil {
				return err
			}
		}
		for _, f := range open {
			name := cmp.Or(f.name, "artifact")
			if err := queueTo(x, contract.RouteArtifactsFailed, contract.ArtifactFailedRequest{HostId: host, ArtifactId: f.id,
				ExecutionId: &execution, Name: &name, Error: f.why, Refused: &yes}); err != nil {
				return err
			}
		}
		return nil
	}, rows.Err()
}

func artifactCall(context any, name string, q any, db dbExec) (any, error) {
	ctx := contextOf(context)
	spec := toolSchemas[name]
	q = jClone(q) // the arguments in JSON form
	keys, isObject := q.(M)
	text := map[string]bool{} // each argument key: its value is text
	bad := !isObject
	for k, v := range keys {
		_, isText := v.(string)
		_, isBool := v.(bool)
		_, known := spec.Properties[k]
		text[k] = isText
		bad = bad || !known || !(isText || isBool)
	}
	for _, k := range spec.Required {
		_, in := keys[k]
		bad = bad || !in
	}
	if bad {
		return nil, errors.New("Invalid artifact tool arguments")
	}
	args := typed[artifactArgs](q)
	var result any
	var err error
	if name == "artifact_save" {
		for k, isText := range text {
			if isText != (spec.Properties[k].Type == "string") {
				err = refusal("invalid type for " + k)
			}
		}
		if err == nil {
			result, err = artifactSave(ctx, args, db)
		}
		var de dbError
		var ur unreadReply
		if err != nil && args.Required && args.Role == "" && !errors.As(err, &de) && !errors.As(err, &ur) {
			err = refuseRequired(ctx, args, db, err)
		}
	} else {
		key := newID()
		kind, seconds := "get", 600
		body := M{"executionId": ctx.ExecutionId.V, "artifactId": args.ArtifactId.V, "inputDir": ctx.InputDir.V}
		if name == "artifact_get" {
			artifact, _ := valStr(args.ArtifactId)
			if command := captureDownloadCommand(db.DB, ctx, artifact); command != "" {
				body["captureCommandId"] = command
			}
		}
		if name == "artifact_list" {
			kind, seconds = "list", 20
			for k, isText := range text {
				if !isText {
					return mcpText(M{"error": "artifact tool refused: " + k + " must be text"}, &yes), nil
				}
			}
			var scope any
			if s := args.Scope; s != "" { // empty is absent, as for the filters
				scope = s
			}
			if scope != nil && scope != "execution" && scope != "project" {
				return mcpText(M{"error": `artifact tool refused: scope must be "execution" or "project"`}, &yes), nil
			}
			taskId, _ := valStr(args.TaskId)
			if scope != nil && (args.ExecutionId != "" || taskId != "") {
				return mcpText(M{"error": "artifact tool refused: scope goes without execution_id and task_id"}, &yes), nil
			}
			// Without a filter an agent lists its own execution's artifacts; the whole project only on request.
			execution := args.ExecutionId // empty is absent, as the transfer drops it
			if execution == "" && taskId == "" && scope != "project" {
				execution, _ = ctx.execution()
			}
			body = M{"executionId": ctx.ExecutionId.V, "filter": M{"executionId": optStr(execution), "taskId": args.TaskId.V, "mediaType": args.MediaType.V, "cursor": args.Cursor.V}}
		}
		if _, err := db.Exec("INSERT INTO transfers(id,kind,body,created_at) VALUES(?,?,?,?)", key, kind, enc(body), nowMs()); err != nil {
			return nil, dbe(err)
		}
		var r *hostReply
		r, err = wait(db.DB, "transfers", key, seconds, false)
		if err == nil {
			if m, ok := r.valueObject(); ok {
				m["transferId"] = key
				result = m
			} else {
				result = M{"state": "pending", "transferId": key, "instruction": "Still in progress on this host; list artifacts later."}
			}
		}
	}
	var de dbError
	var ur unreadReply
	var rf refusal
	switch {
	case err == nil:
		return mcpText(result, nil), nil
	case errors.As(err, &de), errors.As(err, &ur): // a stored reply that does not decode is no refusal: outcome unknown
		return nil, err
	case errors.As(err, &rf):
		return mcpText(M{"error": "artifact tool refused: " + string(rf)}, &yes), nil
	}
	return mcpText(M{"error": "artifact tool refused: " + notLink}, &yes), nil
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

type dbExec struct{ *sql.DB }

func (d dbExec) tx(f func(execer) error) error {
	t, err := d.Begin()
	if err != nil {
		return err
	}
	if err := f(t); err != nil {
		t.Rollback()
		return err
	}
	return t.Commit()
}
