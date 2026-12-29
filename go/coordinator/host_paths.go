package main

import (
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Host-only paths in task text (docs/work-allocation.md#placement-and-selection): a task that names an absolute path
// of one platform's layout runs only on a host of that platform, unless the data ships in FLEET_INPUT_DIR.

// pathPairs are the openers a named path may sit in and their closers: ASCII and typographic quotes, guillemets, CJK
// corner brackets and brackets (a Markdown link target included).
var pathPairs = map[rune]rune{'"': '"', '\'': '\'', '`': '`', '“': '”', '„': '“', '”': '”', '‘': '’', '‚': '’', '’': '’',
	'«': '»', '»': '«', '‹': '›', '「': '」', '『': '』', '(': ')', '[': ']', '{': '}', '<': '>'}

// pathSep is a character that ends an unquoted path: Unicode white space, line and paragraph separators and invisible
// format characters (zero-width space and joiners, word joiner, byte order mark).
func pathSep(r rune) bool {
	return unicode.IsSpace(r) || unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Cf)
}

// cjkStops end an unquoted path too: CJK text puts no space after its full stop, commas and other marks.
const cjkStops = "。、，；：！？…"

// pathBoundary: a path may start at rs[i] only after the text's start, a separator, an opener, or = , ; : (path=/home/x).
func pathBoundary(rs []rune, i int) bool {
	if i == 0 {
		return true
	}
	r := rs[i-1]
	_, opener := pathPairs[r]
	return pathSep(r) || opener || strings.ContainsRune("=,;:", r)
}

// trimPathEnd drops the punctuation after a path: closers and sentence marks in any script (. , ; : ! ? … 。 、 ) ] » ”),
// never / \ _ - * # % @ ~, which end real names.
func trimPathEnd(p string) string {
	return strings.TrimRightFunc(p, func(r rune) bool {
		return !strings.ContainsRune(`/\_-*#%@~`, r) && (unicode.IsPunct(r) || strings.ContainsRune("<>|", r))
	})
}

func hasPrefixFold(rs []rune, prefix string) bool {
	return len(rs) >= len(prefix) && strings.EqualFold(string(rs[:len(prefix)]), prefix)
}

// taskNamedPaths is the one tokenizer. A path starts at a host-only prefix (/home/, /root, /Users/, X:\ or X:/, also
// inside a file:// URI) at a boundary (pathBoundary). Inside an opener it runs to the matching closer on the same line,
// spaces included; otherwise to the next separator (pathSep) or CJK mark (cjkStops). Trailing punctuation is dropped (trimPathEnd), a file URI
// is percent-decoded. A JSON record's cwd is sample data (recordCwdBefore). Paths a files grant serves are omitted;
// other paths are returned once, in order.
func taskNamedPaths(text string, granted ...string) []string {
	rs := []rune(text)
	var out []string
	for i := 0; i < len(rs); i++ {
		if !pathBoundary(rs, i) || recordCwdBefore.MatchString(string(rs[max(0, i-24):i])) {
			continue
		}
		start, uri := i, false
		if hasPrefixFold(rs[i:], "file://") {
			start, uri = i+len("file://"), true
			if hasPrefixFold(rs[start:], "localhost") {
				start += len("localhost")
			}
			if start+3 < len(rs) && rs[start] == '/' && rs[start+2] == ':' {
				start++ // file:///C:/x
			}
		}
		if !hostPathStart(rs[start:]) {
			continue
		}
		end := -1
		if i > 0 && !uri {
			if closer, ok := pathPairs[rs[i-1]]; ok {
				for k := start; k < len(rs) && rs[k] != '\n' && rs[k] != '\r'; k++ {
					if rs[k] == closer {
						end = k
						break
					}
				}
			}
		}
		if end < 0 {
			for end = start; end < len(rs) && !pathSep(rs[end]) && !strings.ContainsRune(cjkStops, rs[end]); end++ {
			}
		}
		p := string(rs[start:end])
		if uri {
			if q, _, _ := strings.Cut(p, "?"); q != "" {
				p = q
			}
			if d, err := url.PathUnescape(p); err == nil {
				p = d
			}
		}
		raw := p
		if pathPlaceholder(raw) {
			i = end
			continue
		}
		p = trimPathEnd(p)
		if strings.HasSuffix(p, "/") && strings.HasPrefix(raw[len(p):], "..") {
			p += ".." // a terminal ".." is a path part, not sentence punctuation; ChrootPath refuses it
		}
		if !uri && strings.HasPrefix(raw[len(p):], ".") && strings.EqualFold(path.Base(p), "%2e") {
			p += "." // the literal half of a bare encoded parent segment is also part of the path
		}
		if _, ok := hostOnlyPlatform(p); ok && !slices.Contains(out, p) && !taskPathCovered(p, uri, granted) {
			out = append(out, p)
		}
		i = end
	}
	return out
}

// recordCwdBefore: the text just before a path makes it the "cwd" member of a JSON record, also one escaped inside
// another string: it tells where something ran. It is the one form read as sample data. Prose around a path cannot tell a
// sample from a path the run needs, so every other form places the run, and a refusal names the path.
var recordCwdBefore = regexp.MustCompile(`"cwd\\*"\s*:\s*\\*"$`)

// pathPlaceholder: a part of p stands for a name the text does not give ("..." or "<code"), so p is no real path.
func pathPlaceholder(p string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), func(part string) bool {
		return part == "..." || part == "…" || strings.HasPrefix(part, "<")
	})
}

// usersPath: p is under /Users/ in any case (/users/ is the same folder on macOS).
func usersPath(p string) bool { return len(p) >= 7 && strings.EqualFold(p[:7], "/Users/") }

// hostPathStart: rs starts a host-only path.
func hostPathStart(rs []rune) bool {
	head := string(rs[:min(len(rs), 8)])
	if strings.HasPrefix(head, "/home/") || usersPath(head) || strings.HasPrefix(head, "/root") &&
		(len(rs) == 5 || !unicode.IsLetter(rs[5]) && !unicode.IsDigit(rs[5]) && rs[5] != '_' && rs[5] != '-' && rs[5] != '.') {
		return true
	}
	return len(rs) >= 3 && rs[1] == ':' && (rs[2] == '\\' || rs[2] == '/') && (rs[0] >= 'a' && rs[0] <= 'z' || rs[0] >= 'A' && rs[0] <= 'Z')
}

// hostOnlyPlatform is the platform a path exists on: /home/ and /root are Linux layout, /Users/ is macOS, X:\ and X:/
// are Windows.
func hostOnlyPlatform(p string) (contract.Platform, bool) {
	switch {
	case strings.HasPrefix(p, "/home/") || p == "/root" || strings.HasPrefix(p, "/root/"):
		return contract.PlatformLinux, true
	case usersPath(p):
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
	case strings.HasPrefix(p, "/home/") || usersPath(p):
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
			listed := func(v string) bool { // macOS paths match in any case, as its file system does
				return slices.ContainsFunc(present, func(q string) bool { return q == v || want == contract.PlatformDarwin && strings.EqualFold(q, v) })
			}
			if !observed || present == nil || listed(key) || listed(path.Dir(key)+"/*") || listed(path.Dir(path.Dir(key))+"/*") {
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

// taskPathText is the text placement scans for named paths: the turn message without the parts Fleet wrote itself (a
// duty bot's wake, botWakeProvenance.Generated), and the linked task's title and expected outcome, so a
// worker launched with "run the linked task" is placed by the task's own paths.
func taskPathText(q *Request, e *dispatchExecution, input string) string {
	text := input
	if q != nil && e.ID != "" && e.BotContext != nil {
		if row, err := q.db().BotTurnMessage(q.ctx(), &e.ID); err == nil {
			if m, err := messageOf(row.Message); err == nil && m.BotWake != nil {
				for _, generated := range m.BotWake.Generated {
					text = strings.Replace(text, generated, "", 1)
				}
			}
		}
	}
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

// grantedFolders are the folders the project's ready, unexpired file-access grants serve to the run's director: the
// server's own paths, which exist on the project's server and not on an executor host.
func grantedFolders(q *Request, projectID, directedBy string) []string {
	if projectID == "" {
		return nil
	}
	rows, err := q.db().AccessGrantList(q.ctx(), projectID)
	if err != nil {
		return nil
	}
	var p *Person
	if directedBy != "" {
		p, _ = resolveAccessTx(q.ctx(), q.tx, directedBy)
	}
	grants := make([]accessGrant, len(rows))
	for i, r := range rows {
		grants[i] = accessGrantOf(db.AccessGrantGetRow(r))
	}
	return usableFolders(grants, p, time.Now())
}

// usableFolders: the folders of the usable files grants (ready, unexpired, audience includes the director p).
func usableFolders(grants []accessGrant, p *Person, now time.Time) []string {
	var out []string
	for _, g := range grants {
		if g.Kind != "files" || g.State != "ready" || g.ExpiresAt != nil && !g.ExpiresAt.After(now) {
			continue
		}
		if len(g.People)+len(g.Groups) > 0 && (p == nil || !grantAudienceAllows(g, p)) {
			continue
		}
		out = append(out, g.Scope.Paths...)
	}
	return out
}

// grantAliasReserved: folder names that are also top-level system directories, matched in any case (usersPath reads
// /Users in any case). A grant whose folder is named like one waives no path by its /<name> alias, or it would waive
// every /home or /Users path of the host; its own server path still counts.
var grantAliasReserved = []string{"home", "Users", "root", "etc", "var", "tmp", "opt", "srv", "mnt"}

// taskPathCovered checks the remote grant without rewriting the task's path.
func taskPathCovered(p string, uri bool, granted []string) bool {
	if len(granted) == 0 {
		return false
	}
	// URI paths were decoded by the tokenizer. Decode bare segments only to
	// identify a parent traversal; all other spelling remains literal.
	if !uri && strings.Contains(p, "%") {
		for segment := range strings.SplitSeq(p, "/") {
			if decoded, err := url.PathUnescape(segment); err == nil && decoded == ".." {
				return false
			}
		}
	}
	return slices.ContainsFunc(granted, func(g string) bool { return grantServes(g, p) })
}

// grantServes: the granted folder g serves the task-named path p.
func grantServes(g, p string) bool {
	if _, err := contract.ChrootPath([]string{g}, p); err != nil {
		return false
	}
	g = path.Clean(g)
	base := path.Base(g)
	if !slices.ContainsFunc(grantAliasReserved, func(r string) bool { return strings.EqualFold(r, base) }) {
		return true
	}
	c := path.Clean("/" + strings.TrimSpace(p))
	return c == g || strings.HasPrefix(c, g+"/")
}
