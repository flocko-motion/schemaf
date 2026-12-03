// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package codegen

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	cli "github.com/flocko-motion/schemaf/cli"
)

// inputsManifestFile records the manifest of codegen's normative inputs: one
// line per input with its SHA-256, so pull requests that change different
// inputs merge without conflicting on it. build and test (schemaf.sh)
// recompute it and refuse when it differs, i.e. when generated files are
// stale. The name stays from the time it held a single digest; each line is
// still sha256sum's. See EXTEND.md › Code Generation.
const inputsManifestFile = "gen/inputs.sha256"

// schemafModule is the framework's module path, as required in go/go.mod.
const schemafModule = "github.com/flocko-motion/schemaf"

// inputGlobs are codegen's normative inputs, relative to the project root.
// This is the single definition: schemaf.sh.tmpl renders the same list into
// its shell implementation (_schemaf_inputs_manifest over the working tree,
// _schemaf_commit_inputs_manifest over a commit for build --output), and a test
// checks that all compute the same manifest. Globs match like bash without dotglob: names
// starting with "." are never inputs.
var inputGlobs = []string{
	"go/api/*.go",
	"go/db/migrations/*",
	"go/db/queries/*",
	"schemaf.toml",
	"compose/*.yml",
}

// inputExcludes are globs removed from the matches of inputGlobs.
var inputExcludes = []string{"go/api/*.gen.go", "go/api/*_test.go"}

// schemaSourceExcludes are base-name globs removed from the matches of the
// globs in gen/schema-sources: generated and test files don't shape schemas.
var schemaSourceExcludes = []string{"*.gen.go", "*_test.go"}

// inputFiles returns the regular files matched by inputGlobs, minus
// inputExcludes and dotfiles, plus those matched by the globs listed in
// gen/schema-sources, minus schemaSourceExcludes and dotfiles; sorted
// byte-wise, without duplicates.
func inputFiles() ([]string, error) {
	var files []string
	for _, g := range inputGlobs {
		matches, err := filepath.Glob(g)
		if err != nil {
			return nil, fmt.Errorf("input glob %s: %w", g, err)
		}
	next:
		for _, m := range matches {
			if strings.HasPrefix(filepath.Base(m), ".") {
				continue
			}
			for _, ex := range inputExcludes {
				if ok, _ := filepath.Match(ex, m); ok {
					continue next
				}
			}
			info, err := os.Stat(m)
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				files = append(files, filepath.ToSlash(m))
			}
		}
	}
	sources, err := readSchemaSources()
	if err != nil {
		return nil, err
	}
	for _, g := range sources {
		matches, err := filepath.Glob(g)
		if err != nil {
			return nil, fmt.Errorf("%s: glob %s: %w", schemaSourcesFile, g, err)
		}
	nextSource:
		for _, m := range matches {
			base := filepath.Base(m)
			if strings.HasPrefix(base, ".") {
				continue
			}
			for _, ex := range schemaSourceExcludes {
				if ok, _ := filepath.Match(ex, base); ok {
					continue nextSource
				}
			}
			info, err := os.Stat(m)
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				files = append(files, filepath.ToSlash(m))
			}
		}
	}
	sort.Strings(files)
	return slices.Compact(files), nil
}

// readSchemaSources returns the globs in gen/schema-sources (none if the
// file is missing). A line with whitespace is an error: the shell side
// couldn't expand it.
func readSchemaSources() ([]string, error) {
	data, err := os.ReadFile(schemaSourcesFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var globs []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if strings.ContainsAny(line, " \t\r") {
			return nil, fmt.Errorf("%s: line %q contains whitespace — run ./schemaf.sh codegen", schemaSourcesFile, line)
		}
		globs = append(globs, line)
	}
	return globs, nil
}

// inputsManifest computes the manifest of codegen's inputs in the current
// directory (the project root): for each input file in sorted order the line
// "<sha256 of file>  <path>\n" (sha256sum's format) followed by an empty line,
// then "schemaf <version>\n". The empty line keeps changes to neighbouring
// inputs off adjacent lines, which git would merge as a conflict.
func inputsManifest() (string, error) {
	files, err := inputFiles()
	if err != nil {
		return "", err
	}
	version, err := readSchemafVersion()
	if err != nil {
		return "", err
	}
	var manifest strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&manifest, "%s  %s\n\n", hex.EncodeToString(sum[:]), f)
	}
	fmt.Fprintf(&manifest, "schemaf %s\n", version)
	return manifest.String(), nil
}

// runInputsManifestGen writes gen/inputs.sha256. It is the last codegen step.
func runInputsManifestGen() error {
	manifest, err := inputsManifest()
	if err != nil {
		return err
	}
	if err := os.MkdirAll("gen", 0755); err != nil {
		return fmt.Errorf("creating gen/: %w", err)
	}
	if err := os.WriteFile(inputsManifestFile, []byte(manifest), 0644); err != nil {
		return fmt.Errorf("writing %s: %w", inputsManifestFile, err)
	}
	cli.Success("Generated %s", inputsManifestFile)
	return nil
}

// readSchemafVersion returns the schemaf version required in go/go.mod. The
// rule matches the shell's (_schemaf_version in schemaf.sh.tmpl): the first
// non-comment line holding the module path directly followed by a field
// starting with "v". A go.mod without one is an error.
func readSchemafVersion() (string, error) {
	f, err := os.Open("go/go.mod")
	if err != nil {
		return "", fmt.Errorf("reading the schemaf version: %w", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 0 && strings.HasPrefix(fields[0], "//") {
			continue
		}
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == schemafModule && strings.HasPrefix(fields[i+1], "v") {
				return fields[i+1], nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("go/go.mod requires no version of %s — run: cd go && go get %s@latest", schemafModule, schemafModule)
}
