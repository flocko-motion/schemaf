package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeNpm logs every call to $FAKE_STATE/npm and acts per files in $FAKE_STATE:
// ci_fail / buildgo_fail make that call fail; ci installs by copying
// $FAKE_STATE/installed (npm's record of the installed tree) into
// node_modules/.package-lock.json.
const fakeNpm = `#!/bin/sh
S="${FAKE_STATE:?}"
echo "npm $* (in ${PWD##*/})" >> "$S/npm"
case "$*" in
  "ci --include=dev")
    [ ! -f "$S/ci_fail" ] || { echo "npm error ci went wrong" >&2; exit 1; }
    mkdir -p node_modules && cp "$S/installed" node_modules/.package-lock.json ;;
  "run --if-present build:go")
    [ ! -f "$S/buildgo_fail" ] || { echo "npm error build:go went wrong" >&2; exit 2; } ;;
  *) echo "fake npm: unhandled call: $*" >&2; exit 1 ;;
esac
`

// frontendLock is a package-lock.json with the root entry, an installed
// package and an optional one for another platform. frontendInstalled is what
// npm records after installing it: no root entry, and no package it didn't
// install. Formatted differently on purpose: the comparison is by content.
const frontendLock = `{
  "name": "frontend",
  "lockfileVersion": 3,
  "requires": true,
  "packages": {
    "": {"name": "frontend", "dependencies": {"vite": "^6.0.0"}},
    "node_modules/vite": {"version": "6.0.1", "resolved": "https://registry.npmjs.org/vite/-/vite-6.0.1.tgz", "dev": true},
    "node_modules/@esbuild/aix-ppc64": {"version": "0.24.0", "optional": true, "os": ["aix"], "cpu": ["ppc64"]}
  }
}
`

const frontendInstalled = `{"name": "frontend", "lockfileVersion": 3, "requires": true, "packages": {
  "node_modules/vite": {"dev": true, "resolved": "https://registry.npmjs.org/vite/-/vite-6.0.1.tgz", "version": "6.0.1"}
}}
`

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// TestPrepareFrontend runs PrepareFrontend against a stub npm (EXTEND.md ›
// build:go, INSTALL.md › schemaf.sh): npm ci --include=dev when node_modules is
// missing or the lockfile differs from what was installed, never otherwise;
// build:go every time; every failure stops with a message that says why.
func TestPrepareFrontend(t *testing.T) {
	const ci, buildGo = "npm ci --include=dev (in frontend)\n", "npm run --if-present build:go (in frontend)\n"
	for _, tc := range []struct {
		name       string
		noFront    bool   // no frontend/package.json
		lock       string // frontend/package-lock.json; "-" = none
		installed  string // node_modules/.package-lock.json; "" = no node_modules
		noNpm      bool
		fail       string // the stub's failure file: ci_fail or buildgo_fail
		wantNpm    string
		wantErr    string // "" = success
		wantStderr string
	}{
		{name: "no frontend", noFront: true},
		{name: "node_modules missing", wantNpm: ci + buildGo},
		{name: "lockfile differs from installed", installed: strings.Replace(frontendInstalled, "6.0.1", "6.0.0", 2),
			wantNpm: ci + buildGo},
		{name: "a locked package is not installed", installed: strings.Replace(frontendInstalled, `"node_modules/vite"`, `"node_modules/vitex"`, 1),
			wantNpm: ci + buildGo},
		{name: "installed matches lockfile", installed: frontendInstalled, wantNpm: buildGo},
		{name: "installed record unreadable", installed: "{not json", wantNpm: ci + buildGo,
			wantStderr: "frontend/node_modules/.package-lock.json"},
		{name: "lockfile missing", lock: "-",
			wantErr: "frontend/package-lock.json is missing — run npm install in frontend/ and commit frontend/package-lock.json"},
		{name: "lockfile unreadable", lock: "{not json",
			wantErr: "frontend/package-lock.json is not valid JSON"},
		{name: "npm not installed", noNpm: true,
			wantErr: "frontend/ needs npm, and npm is not on your PATH"},
		{name: "npm ci fails", fail: "ci_fail", wantNpm: ci,
			wantErr: "npm ci in frontend/ failed"},
		{name: "build:go fails", installed: frontendInstalled, fail: "buildgo_fail", wantNpm: buildGo,
			wantErr: "npm run build:go in frontend/ failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, state, bin := t.TempDir(), t.TempDir(), t.TempDir()
			if !tc.noNpm {
				writeFile(t, filepath.Join(bin, "npm"), fakeNpm, 0755)
			}
			writeFile(t, filepath.Join(state, "installed"), frontendInstalled, 0644)
			if tc.fail != "" {
				writeFile(t, filepath.Join(state, tc.fail), "", 0644)
			}
			if !tc.noFront {
				writeFile(t, filepath.Join(root, "frontend", "package.json"), `{"name": "frontend"}`, 0644)
				switch tc.lock {
				case "":
					writeFile(t, filepath.Join(root, "frontend", "package-lock.json"), frontendLock, 0644)
				case "-":
				default:
					writeFile(t, filepath.Join(root, "frontend", "package-lock.json"), tc.lock, 0644)
				}
			}
			if tc.installed != "" {
				writeFile(t, filepath.Join(root, "frontend", "node_modules", ".package-lock.json"), tc.installed, 0644)
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			t.Setenv("FAKE_STATE", state)

			var stderr strings.Builder
			err := PrepareFrontend(root, &stderr)

			npmCalls, _ := os.ReadFile(filepath.Join(state, "npm"))
			if got := string(npmCalls); got != tc.wantNpm {
				t.Errorf("npm calls:\n%s\nwant:\n%s", got, tc.wantNpm)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want success, got %v\n%s", err, stderr.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr lacks %q:\n%s", tc.wantStderr, stderr.String())
			}
			if tc.fail != "" && !strings.Contains(stderr.String(), "npm error") {
				t.Errorf("npm's own output must reach the user:\n%s", stderr.String())
			}
		})
	}
}

// TestInstalledAsLockedOptional: a locked package that isn't installed is
// fine only when it is optional and for another platform (os, cpu or libc).
func TestInstalledAsLockedOptional(t *testing.T) {
	for _, tc := range []struct {
		entry string
		want  bool
	}{
		{`{"version": "1.0.0", "optional": true, "os": ["aix"]}`, true},
		{`{"version": "1.0.0", "devOptional": true, "cpu": ["ppc64"]}`, true},
		{`{"version": "1.0.0", "optional": true, "libc": ["musl"]}`, true},
		{`{"version": "1.0.0", "optional": true}`, false},
		{`{"version": "1.0.0", "os": ["aix"]}`, false},
	} {
		lock, err := lockPackages([]byte(`{"packages": {"": {}, "node_modules/x": ` + tc.entry + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := installedAsLocked(lock, map[string]any{}); got != tc.want {
			t.Errorf("%s not installed: installed = %v, want %v", tc.entry, got, tc.want)
		}
	}
}
