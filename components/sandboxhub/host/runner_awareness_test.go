package host

import (
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/Phong95/aec-agent-go/components/sandboxhub"
)

// A-234: the client side sends this machine's shell and each folder's path; A-233: a
// service command's $PORT is filled in for cmd.exe. (core/ts: runner-awareness.test.ts.)

func TestRunnerHelloSendsShellAndHostPaths(t *testing.T) {
	dir := t.TempDir()
	set, err := OpenRunnerFolders(t.Context(), []sandboxhub.RunnerFolderSpec{{Path: dir, Name: "app"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hello := sandboxhub.RunnerHelloFor(set)
	if hello.Shell != Shell() || len(hello.Folders) != 1 || hello.Folders[0].HostPath != dir {
		t.Fatalf("hello = %+v", hello)
	}
	if update := sandboxhub.RunnerFoldersUpdateFor(set); update.Folders[0].HostPath != dir {
		t.Fatalf("folders update = %+v", update)
	}
	want := "sh"
	if runtime.GOOS == "windows" {
		want = "cmd.exe"
		if c := os.Getenv("ComSpec"); c != "" {
			want = strings.ToLower(c[strings.LastIndexAny(c, `\/`)+1:])
		}
	}
	if Shell() != want {
		t.Fatalf("Shell() = %q, want %q", Shell(), want)
	}
}

func TestWithPortNumber(t *testing.T) {
	cases := []struct{ in, want string }{
		{"npx vite --port $PORT", "npx vite --port 5173"},
		{"serve -l ${PORT} && echo $PORT$PORT", "serve -l 5173 && echo 51735173"},
		{"echo $PORTS $PORT_X %PORT% $env:PORT", "echo $PORTS $PORT_X %PORT% $env:PORT"},
	}
	for _, c := range cases {
		if got := WithPortNumber(c.in, 5173); got != c.want {
			t.Errorf("WithPortNumber(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
