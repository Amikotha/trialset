package trialset

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"testing"
)

func TestExecutableDigest(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(binary))
	for range 2 {
		if currentBuild().ExecutableDigest != want {
			t.Fatal("missing or unstable executable digest")
		}
	}
}

func TestModuleInfoHidesHostAndLocalPaths(t *testing.T) {
	host := debug.Module{Path: "example.org/private/application", Version: "v1.0.0", Sum: "h1:sum"}
	if m := moduleInfo(host, true); !strings.HasPrefix(m.Path, "sha256:") || m.Sum != host.Sum || m.Version != host.Version {
		t.Fatal("expected an opaque host identity with version and checksum")
	}
	for _, path := range []string{`C:\Users\private\local`, "/home/private/local", "../local"} {
		local := debug.Module{Path: trialsetModule, Replace: &debug.Module{Path: path, Version: "(devel)"}}
		if m := moduleInfo(local, true); m.Path != trialsetModule || m.Replace == nil || m.Replace.Path != "local" {
			t.Fatal("local replacement was not redacted")
		}
	}
}
