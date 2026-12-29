package gitexec

import "testing"

func TestCommandLabel(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"upload-pack", "--stateless-rpc", "/cache/x.git"}, "upload-pack"},
		{[]string{"-c", "core.quotePath=false", "log", "main"}, "log"},
		{[]string{"-c", "log", "--no-pager", "diff"}, "diff"},
		{[]string{"--version"}, "other"},
		{[]string{"secret-branch"}, "other"},
		{[]string{"/cache/x.git", "log"}, "other"},
		{[]string{"-c"}, "other"},
		{nil, "other"},
	} {
		if got := commandLabel(tc.args); got != tc.want {
			t.Errorf("label of %q = %s, want %s", tc.args, got, tc.want)
		}
	}
}
