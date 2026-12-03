// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
)

// PrepareFrontend readies the project's frontend before anything compiles the
// project's Go (dev, test, the app's subcommands; schemaf.sh runs it through
// `schemaf prerun`): it installs the frontend's packages after a checkout or
// pull (INSTALL.md › schemaf.sh), then builds the Node-built code the Go code
// embeds (EXTEND.md › build:go). It must run before the app compiles, so it
// can't live in the app binary. A project without frontend/package.json has
// nothing to do. npm's output goes to w; every failure is an error that says why.
func PrepareFrontend(root string, w io.Writer) error {
	dir := filepath.Join(root, "frontend")
	if _, err := os.Stat(filepath.Join(dir, "package.json")); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := exec.LookPath("npm"); err != nil {
		return fmt.Errorf("frontend/ needs npm, and npm is not on your PATH — install Node.js, which brings npm (INSTALL.md › Prerequisites)")
	}
	need, err := frontendNeedsInstall(dir, w)
	if err != nil {
		return err
	}
	if need {
		fmt.Fprintln(w, "Installing the frontend's packages (npm ci in frontend/)...")
		// dev packages too, whatever NODE_ENV or npm's omit setting says:
		// Vite and the build:go tooling are dev packages, and an install
		// without them would never match the lockfile, so it ran every time.
		if err := npm(dir, w, "ci", "--include=dev"); err != nil {
			return fmt.Errorf("npm ci in frontend/ failed (npm's output above): %w", err)
		}
	}
	if err := npm(dir, w, "run", "--if-present", "build:go"); err != nil {
		return fmt.Errorf("npm run build:go in frontend/ failed (npm's output above): %w", err)
	}
	return nil
}

// frontendNeedsInstall reports whether frontend/node_modules lacks what
// frontend/package-lock.json pins. npm records the installed tree in
// node_modules/.package-lock.json; a missing record means nothing is
// installed, an unreadable one is reported to w and counts as not installed.
// Without a lockfile it refuses: npm ci needs one, and schemaf never falls
// back to npm install.
func frontendNeedsInstall(dir string, w io.Writer) (bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, "package-lock.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("frontend/package-lock.json is missing — run npm install in frontend/ and commit frontend/package-lock.json")
	} else if err != nil {
		return false, err
	}
	lock, err := lockPackages(b)
	if err != nil {
		return false, fmt.Errorf("frontend/package-lock.json is not valid JSON (%v) — run npm install in frontend/ and commit frontend/package-lock.json", err)
	}
	b, err = os.ReadFile(filepath.Join(dir, "node_modules", ".package-lock.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	installed, err := lockPackages(b)
	if err != nil {
		fmt.Fprintf(w, "frontend/node_modules/.package-lock.json is not valid JSON (%v), so npm ci reinstalls\n", err)
		return true, nil
	}
	return !installedAsLocked(lock, installed), nil
}

// lockPackages returns the "packages" map of a package-lock.json or of npm's
// node_modules/.package-lock.json.
func lockPackages(b []byte) (map[string]any, error) {
	var f struct {
		Packages map[string]any `json:"packages"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return f.Packages, nil
}

// installedAsLocked reports whether npm's record of the installed tree is the
// lockfile's: the same packages with the same content, except the lockfile's
// root entry (""), which npm doesn't record, and its optional packages for
// other platforms, which npm doesn't install.
func installedAsLocked(lock, installed map[string]any) bool {
	for path, p := range lock {
		if path == "" {
			continue
		}
		got, ok := installed[path]
		if !ok {
			if !otherPlatformOptional(p) {
				return false
			}
			continue
		}
		if !reflect.DeepEqual(p, got) {
			return false
		}
	}
	for path := range installed {
		if _, ok := lock[path]; !ok {
			return false
		}
	}
	return true
}

// otherPlatformOptional reports whether a lockfile entry is an optional
// package restricted to some platforms, which npm skips on the others.
func otherPlatformOptional(p any) bool {
	m, ok := p.(map[string]any)
	if !ok {
		return false
	}
	optional := m["optional"] == true || m["devOptional"] == true
	_, os := m["os"]
	_, cpu := m["cpu"]
	_, libc := m["libc"]
	return optional && (os || cpu || libc)
}

// npm runs npm in dir with its output on w.
func npm(dir string, w io.Writer, args ...string) error {
	cmd := exec.Command("npm", args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}
