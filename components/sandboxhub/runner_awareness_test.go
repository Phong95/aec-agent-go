package sandboxhub_test

import (
	"strings"
	"testing"

	"github.com/Phong95/aec-agent-go/components/sandboxhub"
)

// A-234: the runner hello's shell and host paths (core/ts: runner-awareness.test.ts).

func TestParseRunnerHelloShellAndHostPaths(t *testing.T) {
	hello, err := sandboxhub.ParseRunnerHello([]byte(`{"type":"hello","protocol":2,"os":"windows","folderName":"app","allowExec":true,` +
		`"folders":[{"name":"app","allowExec":true,"hostPath":"D:\\Github\\app"}],"shell":" cmd.exe "}`))
	if err != nil {
		t.Fatal(err)
	}
	if hello.Shell != "cmd.exe" || hello.Folders[0].HostPath != `D:\Github\app` {
		t.Fatalf("hello = %+v", hello)
	}

	long := strings.Repeat("x", sandboxhub.RunnerMaxHostPath+1)
	hello, err = sandboxhub.ParseRunnerHello([]byte(`{"type":"hello","protocol":2,"os":"windows","folderName":"app","allowExec":true,` +
		`"folders":[{"name":"app","allowExec":true,"hostPath":"` + long + `"},{"name":"lib","allowExec":false,"hostPath":"a\u0007b"}],"shell":"cmd\u0007.exe"}`))
	if err != nil {
		t.Fatal(err)
	}
	if hello.Shell != "" || hello.Folders[0].HostPath != "" || hello.Folders[1].HostPath != "" {
		t.Fatalf("bad values kept: %+v", hello)
	}

	hello, err = sandboxhub.ParseRunnerHello([]byte(`{"type":"hello","protocol":1,"os":"linux","folderName":"app","allowExec":true}`))
	if err != nil || hello.Shell != "" {
		t.Fatalf("older hello = %+v, %v", hello, err)
	}
}
