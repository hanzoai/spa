package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestConsolidateEntryStaticChunks(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("package.json", `{"name":"consolidate-test","type":"module"}`)
	// Shared modules with overlapping consumers to force esbuild to emit multiple
	// bitmask-intersection static chunks when Splitting: true.
	mustWrite("src/state.ts", `
export const state = { count: 0, log: [] as string[] };
export function bump(tag: string) { state.count += 1; state.log.push(tag); return state.count; }
`)
	mustWrite("src/sharedA.ts", `
import { bump } from './state';
export const A_LABEL = 'alpha';
export function runA() { return A_LABEL + ':' + bump('A'); }
`)
	mustWrite("src/sharedB.ts", `
import { bump } from './state';
export default function runB() { return 'beta:' + bump('B'); }
export const B_CONST = 42;
`)
	mustWrite("src/sharedC.ts", `
import { state } from './state';
export function snapshot() { return { count: state.count, log: [...state.log] }; }
`)
	// Lazy route 1 uses sharedA + sharedC
	mustWrite("src/lazy1.ts", `
import { runA, A_LABEL } from './sharedA';
import { snapshot } from './sharedC';
export function execLazy1() { return { a: runA(), label: A_LABEL, snap: snapshot() }; }
`)
	// Lazy route 2 uses sharedB + sharedC + lazySub
	mustWrite("src/lazySub.ts", `
import { B_CONST } from './sharedB';
export const SUB_VAL = B_CONST * 2;
`)
	mustWrite("src/lazy2.ts", `
import runB, { B_CONST } from './sharedB';
import { snapshot } from './sharedC';
import { SUB_VAL } from './lazySub';
export function execLazy2() { return { b: runB(), c: B_CONST, sub: SUB_VAL, snap: snapshot() }; }
`)
	// Lazy route 3 dynamically imports sharedA (tests static+dynamic dual-use shim)
	mustWrite("src/lazy3.ts", `
export async function execLazy3() {
  const mod = await import('./sharedA');
  return mod.A_LABEL + ':' + mod.runA();
}
`)
	// Pure lazy data chunk with zero static deps (should stay completely lazy)
	mustWrite("src/pureLazy.ts", `
export const HUGE_LAZY_MARKER = 'PURE_LAZY_PAYLOAD_ONLY_ON_DEMAND';
`)
	// Main entry statically imports sharedA, sharedB, sharedC and dynamically loads lazy1..3 + pureLazy
	mustWrite("src/main.ts", `
import { runA } from './sharedA';
import runB from './sharedB';
import { snapshot } from './sharedC';

export async function boot() {
  const initial = { a: runA(), b: runB(), snap: snapshot() };
  const [m1, m2, m3, mp] = await Promise.all([
    import('./lazy1'),
    import('./lazy2'),
    import('./lazy3'),
    import('./pureLazy'),
  ]);
  return {
    initial,
    l1: m1.execLazy1(),
    l2: m2.execLazy2(),
    l3: await m3.execLazy3(),
    pure: mp.HUGE_LAZY_MARKER,
    finalSnap: snapshot(),
  };
}
(globalThis as any).__BOOT__ = boot;
`)

	// 1. Baseline build WITHOUT consolidation should have multiple static imports from main.
	rawRes, err := RunBuild(BuildOptions{
		Root:          root,
		Entry:         "src/main.ts",
		OutDir:        "dist-raw",
		NoCache:       true,
		NoConsolidate: true,
	})
	if err != nil {
		t.Fatalf("raw build failed: %v", err)
	}
	rawMainBytes, err := os.ReadFile(publicURLToDiskPath(rawRes.OutDir, "/", rawRes.Manifest.EntryJS))
	if err != nil {
		t.Fatal(err)
	}
	staticChunkImportRE := regexp.MustCompile(`import(?:\{[^}]*\}from|\s)["']/assets/chunks/[^"']+\.js["']`)
	rawStaticImports := staticChunkImportRE.FindAllString(string(rawMainBytes), -1)
	if len(rawStaticImports) < 2 {
		t.Fatalf("expected raw build to emit >=2 static chunk imports from entry, got %d (%v)\nmain:\n%s", len(rawStaticImports), rawStaticImports, string(rawMainBytes))
	}

	// 2. Consolidated build (default).
	res1, err := RunBuild(BuildOptions{
		Root:      root,
		Entry:     "src/main.ts",
		OutDir:    "dist-c1",
		Compress:  true,
		SourceMap: "linked",
		NoCache:   true,
	})
	if err != nil {
		t.Fatalf("consolidated build 1 failed: %v", err)
	}
	mainDisk := publicURLToDiskPath(res1.OutDir, "/", res1.Manifest.EntryJS)
	mainBytes, err := os.ReadFile(mainDisk)
	if err != nil {
		t.Fatal(err)
	}
	if staticChunkImportRE.Match(mainBytes) {
		t.Fatalf("consolidated entry must have ZERO static chunk imports, got:\n%s", string(mainBytes))
	}
	if strings.Contains(string(mainBytes), "PURE_LAZY_PAYLOAD_ONLY_ON_DEMAND") {
		t.Fatalf("pure lazy chunk was incorrectly inlined into main entry!")
	}
	if _, err := os.Stat(mainDisk + ".map"); err != nil {
		t.Fatalf("expected linked sourcemap for consolidated entry: %v", err)
	}

	// 3. Determinism: second consolidated build must match byte-for-byte.
	res2, err := RunBuild(BuildOptions{
		Root:      root,
		Entry:     "src/main.ts",
		OutDir:    "dist-c2",
		Compress:  true,
		SourceMap: "linked",
		NoCache:   true,
	})
	if err != nil {
		t.Fatalf("consolidated build 2 failed: %v", err)
	}
	f1 := collectDirFiles(t, res1.OutDir)
	f2 := collectDirFiles(t, res2.OutDir)
	if len(f1) != len(f2) {
		t.Fatalf("determinism file count mismatch: %d vs %d", len(f1), len(f2))
	}
	for rel, b1 := range f1 {
		if b2, ok := f2[rel]; !ok || !bytes.Equal(b1, b2) {
			t.Fatalf("determinism mismatch on %s", rel)
		}
	}

	// 4. Real runtime verification in Node.js (using a custom ESM loader hook
	//    that maps `/assets/...` URLs to dist-c1/assets/...).
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping ESM runtime execution check")
	}
	loaderPath := filepath.Join(root, "assets-loader.mjs")
	loaderSrc := `
import { pathToFileURL } from 'node:url';
import path from 'node:path';
const distDir = process.env.SPA_TEST_DIST;
export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith('/assets/')) {
    return { shortCircuit: true, url: pathToFileURL(path.join(distDir, specifier)).href };
  }
  return nextResolve(specifier, context);
}
`
	if err := os.WriteFile(loaderPath, []byte(loaderSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	runnerPath := filepath.Join(root, "run-boot.mjs")
	runnerSrc := `
import { register } from 'node:module';
import { pathToFileURL } from 'node:url';
register(pathToFileURL(process.env.SPA_TEST_LOADER).href);
await import(process.env.SPA_TEST_ENTRY);
const out = await globalThis.__BOOT__();
console.log(JSON.stringify(out));
`
	if err := os.WriteFile(runnerPath, []byte(runnerSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBin, runnerPath)
	cmd.Env = append(os.Environ(),
		"SPA_TEST_DIST="+res1.OutDir,
		"SPA_TEST_LOADER="+loaderPath,
		"SPA_TEST_ENTRY="+res1.Manifest.EntryJS,
	)
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node execution of consolidated bundle failed: %v\noutput:\n%s", err, string(outBytes))
	}

	var got struct {
		Initial struct {
			A    string `json:"a"`
			B    string `json:"b"`
			Snap struct {
				Count int      `json:"count"`
				Log   []string `json:"log"`
			} `json:"snap"`
		} `json:"initial"`
		L1 struct {
			A     string `json:"a"`
			Label string `json:"label"`
		} `json:"l1"`
		L2 struct {
			B   string `json:"b"`
			C   int    `json:"c"`
			Sub int    `json:"sub"`
		} `json:"l2"`
		L3        string `json:"l3"`
		Pure      string `json:"pure"`
		FinalSnap struct {
			Count int      `json:"count"`
			Log   []string `json:"log"`
		} `json:"finalSnap"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(outBytes), &got); err != nil {
		t.Fatalf("parse node output failed: %v\nraw: %s", err, string(outBytes))
	}
	// Singleton state must be shared across main + all 3 lazy chunks (total 5 bumps: A, B, A, B, A).
	if got.FinalSnap.Count != 5 {
		t.Fatalf("expected singleton state count=5 across main+lazy chunks, got %+v", got)
	}
	if got.L1.Label != "alpha" || got.L2.C != 42 || got.L2.Sub != 84 {
		t.Fatalf("unexpected lazy chunk values: %+v", got)
	}
	if !strings.HasPrefix(got.L3, "alpha:alpha:") {
		t.Fatalf("unexpected dual static+dynamic shim result: %+v", got.L3)
	}
	if got.Pure != "PURE_LAZY_PAYLOAD_ONLY_ON_DEMAND" {
		t.Fatalf("unexpected pure lazy result: %q", got.Pure)
	}
}

func TestPerformanceBudgetEnforcement(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"name":"budget-test","type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src/main.ts"), []byte(`console.log("hello hanzo performance budget");`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Generous budget passes.
	res, err := RunBuild(BuildOptions{
		Root:            root,
		Entry:           "src/main.ts",
		OutDir:          "dist-ok",
		Compress:        true,
		NoCache:         true,
		MaxEntryBrBytes: 512000,
		MaxInitBrBytes:  1024000,
	})
	if err != nil {
		t.Fatalf("expected build under budget to pass, got: %v", err)
	}

	// Strict entry budget fails clearly.
	_, err = RunBuild(BuildOptions{
		Root:            root,
		Entry:           "src/main.ts",
		OutDir:          "dist-fail-entry",
		Compress:        true,
		NoCache:         true,
		MaxEntryBrBytes: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "performance budget exceeded: entry JS brotli") {
		t.Fatalf("expected entry budget error, got: %v", err)
	}

	// Strict initial transfer budget fails clearly (even on cache hit).
	_, err = RunBuild(BuildOptions{
		Root:           root,
		Entry:          "src/main.ts",
		OutDir:         "dist-fail-init",
		Compress:       true,
		MaxInitBrBytes: res.Manifest.InitialTransferBrotliBytes - 1,
	})
	if err == nil || !strings.Contains(err.Error(), "performance budget exceeded: initial transfer brotli") {
		t.Fatalf("expected initial transfer budget error, got: %v", err)
	}
}
