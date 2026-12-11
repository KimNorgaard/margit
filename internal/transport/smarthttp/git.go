package smarthttp

import (
	"io"
	"net/http"
	"regexp"

	"github.com/KimNorgaard/margit/internal/gitexec"
)

var gitProtocol = regexp.MustCompile(`^[A-Za-z0-9=:._-]{1,256}$`)

// git runs git upload-pack --stateless-rpc on gitDir, with extra as an
// additional flag when it isn't empty.
func (h *handler) git(r *http.Request, gitDir string, stdin io.Reader, stdout io.Writer, extra string) error {
	args := []string{"upload-pack", "--stateless-rpc"}
	if extra != "" {
		args = append(args, extra)
	}
	var env []string
	if p := r.Header.Get("Git-Protocol"); gitProtocol.MatchString(p) {
		env = append(env, "GIT_PROTOCOL="+p)
	}
	cmd := gitexec.Command(r.Context(), env, append(args, gitDir)...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	return gitexec.Run(cmd)
}
