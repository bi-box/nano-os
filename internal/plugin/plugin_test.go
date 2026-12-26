package plugin

import (
	"context"
	"runtime"
	"strings"
	"testing"
)

func TestPluginSaveListAndSandboxedRun(t *testing.T) {
	dir := t.TempDir()
	cmd := `echo "HI_$NANO_ARG_NAME"`
	if runtime.GOOS == "windows" {
		cmd = `echo HI_%NANO_ARG_NAME%`
	}
	_, err := Save(dir, Manifest{
		ID:         "hello",
		Name:       "Hello Plugin",
		Desc:       "Echo test",
		Command:    cmd,
		TimeoutSec: 10,
		MemLimitMB: 16,
		Fields:     []Field{{Key: "NAME", Label: "名字", Default: "world"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list := List(dir)
	if len(list) != 1 || list[0].ID != "hello" {
		t.Fatalf("unexpected list: %+v", list)
	}
	out, err := Run(context.Background(), dir, "hello", map[string]string{"NAME": "NanoEngine"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "success" || !strings.Contains(out.Output, "HI_NanoEngine") {
		t.Fatalf("unexpected run output: %+v", out)
	}
}
