package smarthttp

import (
	"io"
	"net/http"
	"regexp"

	"github.com/KimNorgaard/margit/internal/gitexec"
)

var gitProtocol = regexp.MustCompile(`^[A-Za-z0-9=:._-]{1,256}$`)

// git runs git <service> --stateless-rpc on gitDir, with env added to its
// environment.
func (h *handler) git(r *http.Request, gitDir string, stdin io.Reader, stdout io.Writer, service string, advertise bool, env []string) error { //nolint:revive // argument-limit: one call per route, each with its own mix
	if p := r.Header.Get("Git-Protocol"); gitProtocol.MatchString(p) {
		env = append(env, "GIT_PROTOCOL="+p)
	}
	var args []string
	if service == receivePack {
		args = h.receiveConfig()
	}
	args = append(args, service, "--stateless-rpc")
	if advertise {
		args = append(args, "--advertise-refs")
	}
	// Fetches and advertisements write nothing, and only a push runs the
	// hooks. See docs/adr/0071-git-read-paths-and-process-groups.md.
	access := gitexec.Read
	if service == receivePack && !advertise {
		access = gitexec.Push
	}
	cmd := h.Git.Command(r.Context(), gitDir, access, env, append(args, gitDir)...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	return gitexec.Run(cmd)
}

func (h *handler) receiveConfig() []string {
	return []string{
		"-c", "core.hooksPath=" + h.Hooks.HooksDir(),
		"-c", "receive.unpackLimit=1",
		"-c", "receive.fsckObjects=true",
		"-c", "receive.denyDeleteCurrent=ignore",
		"-c", "receive.shallowUpdate=true",
	}
}
