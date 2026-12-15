package main

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"fleet/contract"
)

// Host-only paths in task text (docs/work-allocation.md#placement-and-selection): a task that names an absolute path
// of one platform's layout runs only on a host of that platform, unless the data ships in FLEET_INPUT_DIR.

// taskNamedPaths is the one tokenizer: the text splits on every Unicode whitespace character, each token loses the
// quoting and brackets around it and the punctuation after it, and every token that starts a host-only path is returned
// once, in order.
func taskNamedPaths(text string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(text, unicode.IsSpace) {
		tok = strings.TrimLeft(tok, "\"'`([{<")
		tok = strings.TrimRight(tok, "\"'`)]}>.,;:!?")
		if p, ok := hostOnlyPlatform(tok); ok && p != "" && !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

// hostOnlyPlatform is the platform a path exists on: /home/ and /root are Linux layout, /Users/ is macOS, X:\ and X:/
// are Windows.
func hostOnlyPlatform(p string) (contract.Platform, bool) {
	switch {
	case strings.HasPrefix(p, "/home/") || p == "/root" || strings.HasPrefix(p, "/root/"):
		return contract.PlatformLinux, true
	case strings.HasPrefix(p, "/Users/"):
		return contract.PlatformDarwin, true
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		(p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z'):
		return contract.PlatformWin32, true
	}
	return "", false
}

func pathBase(p string) string {
	return path.Base(strings.ReplaceAll(p, `\`, "/"))
}

// pathKey is the part of a path the host observation lists: a home (/home/u, /Users/u) and its direct child, or /root
// and its direct child. Deeper components are not observed.
func pathKey(p string) (string, bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/root" || strings.HasPrefix(p, "/root/"):
		return "/" + strings.Join(parts[:min(len(parts), 2)], "/"), true
	case strings.HasPrefix(p, "/home/") || strings.HasPrefix(p, "/Users/"):
		return "/" + strings.Join(parts[:min(len(parts), 3)], "/"), true
	}
	return "", false
}

// hostPathSkip names the first task path the host lacks. A path of another platform is lacking. On the platform, a host
// that observed its paths (present not nil) must list the path's key; one that did not is unknown and passes. An
// attachment whose file name is the path's last component ships that path's data in FLEET_INPUT_DIR and waives it; each
// attachment waives one path, and any other attachment waives nothing.
func hostPathSkip(paths []string, attachmentNames []string, platform string, present []string) (string, bool) {
	left := slices.Clone(attachmentNames)
	for _, p := range paths {
		want, _ := hostOnlyPlatform(p)
		if string(want) == platform {
			key, observed := pathKey(p)
			if !observed || present == nil || slices.Contains(present, key) || slices.Contains(present, path.Dir(key)+"/*") ||
				slices.Contains(present, path.Dir(path.Dir(key))+"/*") {
				continue // an unreadable home or parent (/home, /Users) lists itself+"/*": what is below is unobserved
			}
		}
		if i := slices.Index(left, pathBase(p)); i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		return p, true
	}
	return "", false
}

// taskPathText is the text placement scans for named paths: the turn message and the linked task's title, expected
// outcome and live check, so a worker launched with "run the linked task" is placed by the task's own paths.
func taskPathText(q *Request, e *dispatchExecution, input string) string {
	text := input
	id := e.DeliveryID
	if id == "" && e.SessionID != "" {
		if s, err := dispatchSessionByID(q, e.SessionID); err == nil {
			id = firstString(s.DeliveryID, s.TaskID)
		}
	}
	if id == "" {
		return text
	}
	if t, err := q.db().TaskGet(q.ctx(), id); err == nil {
		text += "\n" + t.Title + "\n" + deref(t.ExpectedOutcome)
	}
	return text
}
