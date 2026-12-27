// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package codegen

import (
	"fmt"
	"os"
	"os/exec"
	"path"

	cli "github.com/flocko-motion/schemaf/cli"
)

// The TypeScript client generator, pinned to an exact version: an unpinned npx
// fetches whatever is newest, so the same openapi.json could produce a
// different api.gen.ts from one day to the next. Requires Node >= 24 (INSTALL.md › Prerequisites).
const (
	swaggerTSAPIPkg     = "swagger-typescript-api"
	swaggerTSAPIVersion = "13.14.0"
)

// apitsArgs are the npx arguments that generate api.gen.ts with the pinned generator.
func apitsArgs() []string {
	return []string{"--yes", swaggerTSAPIPkg + "@" + swaggerTSAPIVersion, "generate",
		"-p", "gen/openapi.json",
		"-o", path.Dir(apitsOut),
		"--name", path.Base(apitsOut),
		// Enums as unions of their values (type S = "a" | "b"), not TS
		// enums: callers pass plain literals, and nothing exists at runtime.
		"--enum-style=union",
	}
}

// apitsOut is where the generator writes the client.
const apitsOut = "frontend/src/api/generated/api.gen.ts"

// apiInstanceTS is appended to api.gen.ts: the finished client. Every path
// starts with /api/, so all methods are in the generator's namespace "api".
const apiInstanceTS = `
import { clientFetch } from "./connection.gen";

/**
 * The finished client: every endpoint of the API is a method on it. It
 * carries calls through a dropped connection and throws typed errors (see
 * connection.gen.ts).
 */
export const api = new Api({ customFetch: clientFetch }).api;
`

// appendAPIInstance adds the finished client to the generated file.
func appendAPIInstance(file string) error {
	src, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading the generated client: %w", err)
	}
	if err := os.WriteFile(file, append(src, apiInstanceTS...), 0644); err != nil {
		return fmt.Errorf("adding the api instance: %w", err)
	}
	return nil
}

func runAPITS() error {
	if _, err := os.Stat("gen/openapi.json"); os.IsNotExist(err) {
		cli.Warning("gen/openapi.json not found — skipping TypeScript client generation")
		return nil
	}
	cmd := exec.Command("npx", apitsArgs()...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("swagger-typescript-api: %w", err)
	}
	if err := appendAPIInstance(apitsOut); err != nil {
		return err
	}
	cli.Success("Generated %s", apitsOut)
	return nil
}
