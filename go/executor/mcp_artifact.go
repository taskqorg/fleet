package main

// Artifact tools of the delegation server: artifact_save spools a file from the working area (walked component by
// component with openat O_NOFOLLOW below the selected root) or inline text. artifact_list (own execution by
// default, paged) and artifact_get also queue transfers.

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

const artifactSaveInputs = "For a file, pass path as a string pointing to an existing file. For inline text, pass text, name and media_type (for example text/plain). Pass exactly one of path or text."

const artifactStageFailure = "could not stage artifact bytes. Retry artifact_save and report a Fleet storage problem if it persists"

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
		return nil, err
	}
	for i, p := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC // O_NONBLOCK: a FIFO never blocks the open
		if i+1 < len(parts) {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, p, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), parts[len(parts)-1]), nil
}

// pathParts: the components of a slash path without empty and "." ones; nil when one is "..".
func pathParts(path string) []string {
	parts := []string{}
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

// artifactFile opens the file a path names and gives its name below its root, also with a refusal of that file.
func artifactFile(ctx *delegationContext, path string) (*os.File, string, error) {
	if ctx.Workdir == nil {
		return nil, "", refusal("no working area is available. Use inline text for a text artifact or retry in a run with a working area")
	}
	workdir := *ctx.Workdir
	parts := pathParts(path)
	if parts == nil {
		return nil, "", refusal("path contains a '..' component. Rewrite it without '..' using a path relative to the working area or an expanded absolute path in an allowed root")
	}
	if len(parts) == 0 {
		return nil, "", refusal("path does not name a file. Pass the path to an existing regular file")
	}
	legacyAbsolute := false // an unmatched absolute path keeps its former meaning: below the working area
	if strings.HasPrefix(path, "/") {
		legacyAbsolute = true
		// The run's own temporary directory (TMPDIR, run-tmp/<execution>) holds files the agent made for this turn; its
		// input folder (FLEET_INPUT_DIR) holds files Fleet handed it, a connection download (files_get) among them. Both
		// are saved from there as from the working area, so a file never has to be copied into the worktree first.
		roots := []string{}
		for _, dir := range []*string{ctx.TempDir, ctx.CaptureDir} {
			if dir != nil {
				roots = append(roots, *dir)
			}
		}
		if in, ok := ctx.InputDir.V.(string); ok && in != "" {
			roots = append(roots, in)
		}
		if inside := insideParts(workdir, parts); inside != nil {
			parts, legacyAbsolute = inside, false
		} else {
			for _, root := range roots {
				if inside := insideParts(root, parts); inside != nil {
					workdir, parts, legacyAbsolute = root, inside, false
					break
				}
			}
		}
	}
	name := strings.Join(parts, "/")
	f, err := openInside(workdir, parts)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT) && legacyAbsolute:
			return nil, name, refusal("file was not found in an allowed location. Use a working-area-relative path or an expanded absolute path under the working area, the run's TMPDIR or FLEET_INPUT_DIR. Copy the file into the run's TMPDIR if it is outside those roots")
		case errors.Is(err, unix.ENOENT):
			return nil, name, refusal("file was not found. Check the path or regenerate the file there, then retry with its actual path")
		case errors.Is(err, unix.ELOOP):
			return nil, name, refusal("path points to a symlink. Copy the file to a regular file under an allowed root and pass the copy's path")
		case errors.Is(err, unix.ENOTDIR):
			return nil, name, refusal("a parent component is not a directory or is a symlink. Use real directories below an allowed root")
		case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
			return nil, name, refusal("path is not readable by this run. Use a readable copy in the working area or the run's TMPDIR")
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENAMETOOLONG):
			return nil, name, refusal("path has an invalid file or directory name. Use a valid, shorter path to the file")
		default:
			return nil, name, refusal("path could not be opened. Use a readable regular file under the working area, the run's TMPDIR or FLEET_INPUT_DIR")
		}
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, name, refusal("could not inspect the opened file. Regenerate the file or retry with a readable regular copy")
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, name, refusal("path does not name a regular file. Pass a path to a regular file under an allowed root")
	}
	if st.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, name, refusal("file has a link count other than one. Make a fresh copy under an allowed root and pass the copy's path")
	}
	return f, name, nil
}

func artifactSave(ctx *delegationContext, q artifactArgs, db dbExec) (any, error) {
	diagnostic := q.Role == contract.BlockedDiagnosticRole
	if q.Role != "" && (!diagnostic || q.Required) {
		return nil, refusal("role must be blocked-diagnostic for an optional artifact. Omit role for an ordinary artifact")
	}
	if diagnostic && str0(ctx.CommandId) == "" {
		return nil, refusal("blocked diagnostics require this run's native command. Omit role to save an ordinary artifact")
	}
	if (q.Path == nil) == (q.Text == nil) {
		return nil, refusal(artifactSaveInputs)
	}
	name, _ := valStr(q.Name)
	media, _ := valStr(q.MediaType)
	var input io.Reader
	if q.Text != nil {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(media) == "" {
			return nil, refusal("inline text requires a nonblank name and media_type. Supply a name and a MIME type such as text/plain")
		}
		base, params, err := mimetype.ParseMediaType(media)
		if err != nil || base == "" || !strings.Contains(base, "/") {
			return nil, refusal("invalid media_type. Use a MIME type such as text/plain")
		}
		if charset, set := params["charset"]; set && !strings.EqualFold(charset, "utf-8") {
			return nil, refusal("inline text uses UTF-8. Remove the charset parameter or set it to utf-8")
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
		return nil, refusal(artifactStageFailure)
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
// (reportRefusedFiles), and tells the agent the name that settles it: the name given, or the one its path has.
func refuseRequired(ctx *delegationContext, q artifactArgs, db dbExec, err error) error {
	why := artifactStageFailure
	var rf refusal
	if errors.As(err, &rf) {
		why = string(rf)
	}
	name, _ := valStr(q.Name)
	nameUsesAbsolutePath := false
	if strings.TrimSpace(name) == "" {
		name = ""
		if q.Path != nil {
			var f *os.File
			if f, name, _ = artifactFile(ctx, *q.Path); f != nil {
				f.Close()
			}
			name = cmp.Or(name, *q.Path)
			nameUsesAbsolutePath = filepath.IsAbs(*q.Path) &&
				(name == *q.Path || name == strings.Join(pathParts(*q.Path), "/"))
		}
	}
	// The coordinator takes no empty, "." or ".." component.
	name = strings.Join(slices.DeleteFunc(strings.Split(name, "/"), func(p string) bool { return p == "" || p == "." || p == ".." }), "/")
	if _, err := db.Exec("INSERT INTO transfers(id,kind,body,state,response,created_at) VALUES(?,'upload',?,'failed',?,?)", newID(),
		enc(M{"name": name, "executionId": ctx.ExecutionId.V, "required": true, "hostRefusal": why}), enc(M{"state": "failed", "error": why}), nowMs()); err != nil {
		return dbe(err)
	}
	if name == "" {
		return refusal(why + "; the file is required: save it with required=true before the run ends, or the run fails")
	}
	if nameUsesAbsolutePath {
		return refusal(why + "; the file is required: retry before the run ends with required=true and set name to the original path with empty, '.' and '..' components removed. Join the remaining components with '/' (for example, /tmp/proof.txt becomes tmp/proof.txt)")
	}
	return refusal(why + "; the file is required: save it with the name " + enc(name) + " before the run ends, or the run fails")
}

// reportRefusedFiles queues, for an ending run, the declaration and the refusal of each required file that
// artifact_save refused and no later save of that name supplied. A refusal that named nothing takes any later required
// save. A file that an optional save supplied is only declared. It reads through x: the caller's transaction holds the
// journal's one connection.
func reportRefusedFiles(x execer, host, execution string) error {
	var raw string
	if err := x.QueryRow(`SELECT json_group_array(json_object('id',id,'job',json(body))) FROM (SELECT id,body FROM transfers
		WHERE kind='upload' AND json_extract(body,'$.executionId')=? ORDER BY rowid)`, execution).Scan(&raw); err != nil {
		return err
	}
	type upload struct {
		ID  string `json:"id"`
		Job struct {
			Name        string `json:"name"`
			Role        string `json:"role"`
			DerivedFrom string `json:"derivedFrom"`
			Required    bool   `json:"required"`
			HostRefusal string `json:"hostRefusal"`
		} `json:"job"`
	}
	var uploads, open []upload
	if err := json.Unmarshal([]byte(raw), &uploads); err != nil {
		return err
	}
	var declare []string
	for _, u := range uploads {
		if u.Job.Role != "" || u.Job.DerivedFrom != "" {
			continue
		}
		before := len(open)
		open = slices.DeleteFunc(open, func(f upload) bool {
			return f.Job.Name == u.Job.Name || f.Job.Name == "" && u.Job.Required
		})
		if u.Job.HostRefusal != "" {
			open = append(open, u)
		} else if len(open) < before && !u.Job.Required {
			declare = append(declare, u.Job.Name)
		}
	}
	for _, f := range open {
		declare = append(declare, cmp.Or(f.Job.Name, "artifact"))
	}
	for _, name := range declare {
		if err := queueTo(x, contract.RouteArtifactsDeclare, contract.ArtifactDeclareRequest{HostId: host, ExecutionId: execution, Name: name}); err != nil {
			return err
		}
	}
	for _, f := range open {
		name := cmp.Or(f.Job.Name, "artifact")
		if err := queueTo(x, contract.RouteArtifactsFailed, contract.ArtifactFailedRequest{HostId: host, ArtifactId: f.ID,
			ExecutionId: &execution, Name: &name, Error: f.Job.HostRefusal, Refused: &yes}); err != nil {
			return err
		}
	}
	return nil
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
	args := typed[artifactArgs](q)
	// A diagnostic is optional evidence, also when the call marks it required.
	required := name == "artifact_save" && (args.Required || keys["required"] == "true") && args.Role != contract.BlockedDiagnosticRole
	if bad {
		if name == "artifact_save" {
			err := refusal("invalid arguments. " + artifactSaveInputs + " Use required as a boolean and omit unrecognized fields.")
			if required {
				savedErr := refuseRequired(ctx, args, db, err)
				var de dbError
				if errors.As(savedErr, &de) {
					return nil, savedErr
				}
				return mcpText(M{"error": "artifact tool refused: " + savedErr.Error()}, &yes), nil
			}
			return nil, err
		}
		return nil, errors.New("Invalid artifact tool arguments")
	}
	var result any
	var err error
	if name == "artifact_save" {
		for k, isText := range text {
			if isText != (spec.Properties[k].Type == "string") {
				err = refusal(k + " must be a " + spec.Properties[k].Type + ". " + artifactSaveInputs)
			}
		}
		if err == nil {
			result, err = artifactSave(ctx, args, db)
		}
		var de dbError
		var ur unreadReply
		if err != nil && required && !errors.As(err, &de) && !errors.As(err, &ur) {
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
	if name == "artifact_save" {
		return mcpText(M{"error": "artifact tool refused: " + artifactStageFailure}, &yes), nil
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
