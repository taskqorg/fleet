package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// tccFolders: the owner's macOS folders behind TCC prompts. A run that reads one makes macOS ask the owner, with the
// prompt attributed to the executor; a single Allow would open the folder to every run. Seatbelt refuses first (EPERM),
// so no prompt appears.
func tccFolders(homes ...string) []string {
	var out []string
	for _, h := range homes {
		if h == "" || !filepath.IsAbs(h) {
			continue
		}
		for _, d := range []string{"Desktop", "Documents", "Downloads", "Pictures", "Music", "Movies",
			"Library/Mobile Documents", "Library/CloudStorage", "Library/Photos", "Library/Containers/com.apple.Photos"} {
			p := filepath.Join(h, d)
			dup := false
			for _, o := range out {
				dup = dup || o == p
			}
			if !dup {
				out = append(out, p)
			}
		}
	}
	return append(out, "/Volumes") // network volumes and external media
}

func tccHomes() []string {
	homes := []string{os.Getenv("HOME")}
	if u, err := user.Current(); err == nil {
		homes = append(homes, u.HomeDir)
	}
	return homes
}

// tccDenyRules is the Seatbelt text that refuses every access to tccFolders. Append it to an allow-default or a
// deny-default profile.
func tccDenyRules(folders []string) string {
	q := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
	var b strings.Builder
	for _, f := range folders {
		b.WriteString(`(deny file-read* file-write* (subpath "` + q(f) + `"))`)
	}
	return b.String()
}

// harnessSandboxArgv wraps a harness command in sandbox-exec on macOS with the private-folder denies. Codex applies its
// own Seatbelt, which cannot nest, so it is left to the code-shell profile. Other systems and harnesses are unchanged.
func harnessSandboxArgv(goos, harness string, path string, args []string) (string, []string) {
	if goos != "darwin" || harness == "codex" {
		return path, args
	}
	const tool = "/usr/bin/sandbox-exec"
	profile := tccOnlyProfile()
	return tool, append([]string{tool, "-p", profile, path}, args[1:]...)
}

// gitignoreEscape keeps a home path literal in Claude's gitignore-style patterns.
var gitignoreEscape = strings.NewReplacer(`\\`, `\\\\`, "[", `\[`, "]", `\]`, "*", `\*`, "?", `\?`)

// claudeTCCDenies: Claude permission rules refusing its file tools in the folders ("//" marks an absolute path).
func claudeTCCDenies(folders []string) []string {
	var out []string
	for _, f := range folders {
		for _, t := range []string{"Read", "Edit"} {
			out = append(out, t+"(/"+gitignoreEscape.Replace(f)+"/**)")
		}
	}
	return out
}

// tccOnlyProfile: an allow-default Seatbelt profile whose only effect is the private-folder denies.
func tccOnlyProfile() string {
	return "(version 1)(allow default)" + tccDenyRules(tccFolders(tccHomes()...))
}
