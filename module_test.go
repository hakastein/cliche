package cliche_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hakastein/cliche"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(content), 0o644))
	}
	return dir
}

func TestCallRunsLibraryModuleAndCommandScript(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		files  map[string]string
		module string
		export string
		args   []any
		want   any
	}{
		{
			name:   "named export with bridged arguments",
			files:  map[string]string{"math.js": `exports.add = (a, b, opt) => a + b + opt.bias;`},
			module: "math.js",
			export: "add",
			args:   []any{int64(2), int64(3), object("bias", int64(10))},
			want:   int64(15),
		},
		{
			name:   "module.exports function itself",
			files:  map[string]string{"greet.js": `module.exports = (who) => "hi " + who;`},
			module: "greet.js",
			export: "",
			args:   []any{"world"},
			want:   "hi world",
		},
		{
			name: "requires a relative library module and calls the app API",
			files: map[string]string{
				"lib/part.js": `exports.tag = (s) => "[" + s + "]";`,
				"step.js": lines(
					`const part = require("./lib/part");`,
					`const api = require("api");`,
					`exports.run = (s) => api.record(part.tag(s));`,
				),
			},
			module: "step.js",
			export: "run",
			args:   []any{"ok"},
			want:   "[ok]",
		},
		{
			name:   "async export resolving an async API call and an app promise",
			files:  map[string]string{"async.js": lines(`const api = require("api");`, `exports.run = async (n) => (await api.twice(n)) + (await api.settled()).length;`)},
			module: "async.js",
			export: "run",
			args:   []any{int64(4)},
			want:   int64(13),
		},
		{
			name: "module with exports.definition runs like a library module",
			files: map[string]string{
				"cmd.js": lines(
					`exports.definition = { short: "Run", long: "Run it." };`,
					`exports.command = () => "from command";`,
					`exports.helper = (x) => x + "!";`,
				),
			},
			module: "cmd.js",
			export: "helper",
			args:   []any{"yes"},
			want:   "yes!",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := writeFiles(t, tc.files)
			var recorded recorder
			api := object(
				"record", recorded.Func("record", func(args []any) (any, error) { return args[0], nil }),
				"twice", cliche.Async(func(_ context.Context, args ...any) (any, error) { return args[0].(int64) * 2, nil }),
				"settled", cliche.Func(func(context.Context, ...any) (any, error) {
					p := new(cliche.Promise)
					p.Settle("first", nil)
					return p, nil
				}),
			)
			env := cliche.Env{Modules: map[string]any{"api": api}}

			got, err := cliche.Call(context.Background(), cliche.Dir(dir), tc.module, tc.export, env, tc.args...)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.module == "step.js" {
				require.Len(t, recorded.recorded(), 1)
				assert.Equal(t, call{
					name: "record", args: []any{"[ok]"},
					file: filepath.Join(dir, "step.js"), line: 3, column: 32,
				}, recorded.recorded()[0])
			}
		})
	}
}

func TestCallGivesFreshEnvironmentPerRun(t *testing.T) {
	t.Parallel()
	dir := writeFiles(t, map[string]string{"counter.js": lines(
		`let count = 0;`,
		`exports.next = () => ++count;`,
	)})
	source := cliche.Dir(dir)

	first, err := cliche.Call(context.Background(), source, "counter.js", "next", cliche.Env{})
	require.NoError(t, err)
	second, err := cliche.Call(context.Background(), source, "counter.js", "next", cliche.Env{})
	require.NoError(t, err)

	assert.Equal(t, [2]any{int64(1), int64(1)}, [2]any{first, second})
}

func TestCallReturnsTheSameErrorTypesAsRun(t *testing.T) {
	t.Parallel()
	t.Run("script errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			files  map[string]string
			module string
			export string
			line   int
		}{
			{
				name:   "uncaught throw",
				files:  map[string]string{"mod.js": lines(`exports.run = () => {`, `  throw new Error("boom");`, `};`)},
				module: "mod.js", export: "run", line: 2,
			},
			{
				name:   "strict mode rejects undeclared assignment",
				files:  map[string]string{"mod.js": lines(`exports.run = () => {`, `  x = 1;`, `};`)},
				module: "mod.js", export: "run", line: 2,
			},
			{
				name: "rejected promise after await",
				files: map[string]string{"mod.js": lines(
					`const api = require("api");`,
					`exports.run = async () => {`,
					`  await api.twice(1);`,
					`  throw new Error("later");`,
					`};`,
				)},
				module: "mod.js", export: "run", line: 4,
			},
			{
				name:   "unsettled promise with nothing left to settle it",
				files:  map[string]string{"mod.js": `exports.run = async () => await new Promise(() => {});`},
				module: "mod.js", export: "run", line: 0,
			},
			{
				name:   "missing export",
				files:  map[string]string{"mod.js": `exports.other = () => 1;`},
				module: "mod.js", export: "run", line: 0,
			},
			{
				name:   "module.exports is not a function",
				files:  map[string]string{"mod.js": `exports.run = () => 1;`},
				module: "mod.js", export: "", line: 0,
			},
			{
				name:   "returning undefined",
				files:  map[string]string{"mod.js": `exports.run = () => {};`},
				module: "mod.js", export: "run", line: 0,
			},
			{
				name:   "missing module file",
				files:  map[string]string{},
				module: "missing.js", export: "run", line: 0,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := writeFiles(t, tc.files)
				env := cliche.Env{Modules: map[string]any{"api": asyncAPI()}}

				_, err := cliche.Call(context.Background(), cliche.Dir(dir), tc.module, tc.export, env)

				failed := requireAs[*cliche.ScriptError](t, err)
				assert.Equal(t, [2]any{filepath.Join(dir, tc.module), tc.line}, [2]any{failed.File, failed.Line})
			})
		}
	})

	t.Run("uncaught app error from sync and async functions", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			body string
		}{
			{name: "sync Func error", body: `exports.run = () => api.failSync();`},
			{name: "rejected Async promise", body: `exports.run = async () => await api.fail();`},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := writeFiles(t, map[string]string{"mod.js": lines(`const api = require("api");`, tc.body)})
				api := object(
					"failSync", cliche.Func(func(context.Context, ...any) (any, error) {
						return nil, &appError{code: "E_APP", err: errSentinel}
					}),
					"fail", cliche.Async(func(context.Context, ...any) (any, error) {
						return nil, &appError{code: "E_APP", err: errSentinel}
					}),
				)

				_, err := cliche.Call(context.Background(), cliche.Dir(dir), "mod.js", "run",
					cliche.Env{Modules: map[string]any{"api": api}})

				assert.ErrorIs(t, err, errSentinel)
			})
		}
	})

	t.Run("cancelled context interrupts Call and waits for Async goroutines", func(t *testing.T) {
		t.Parallel()
		dir := writeFiles(t, map[string]string{"mod.js": lines(
			`const api = require("api");`,
			`exports.run = async () => { api.hold(); api.cancel(); await api.signal(); };`,
		)})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		finished := make(chan struct{})
		api := object(
			"hold", cliche.Async(func(ctx context.Context, _ ...any) (any, error) {
				<-ctx.Done()
				time.Sleep(20 * time.Millisecond)
				close(finished)
				return nil, nil
			}),
			"signal", cliche.Func(func(context.Context, ...any) (any, error) { return new(cliche.Promise), nil }),
			"cancel", cliche.Func(func(context.Context, ...any) (any, error) { cancel(); return cliche.Undefined{}, nil }),
		)

		_, err := cliche.Call(ctx, cliche.Dir(dir), "mod.js", "run", cliche.Env{Modules: map[string]any{"api": api}})

		interrupted := requireAs[*cliche.InterruptedError](t, err)
		assert.ErrorIs(t, interrupted, context.Canceled)
		assert.True(t, isClosed(finished))
	})

	t.Run("uncaught fs error is FileError", func(t *testing.T) {
		t.Parallel()
		dir := writeFiles(t, map[string]string{"mod.js": lines(
			`const fs = require("fs");`,
			`exports.run = (p) => fs.readFileSync(p, "utf8");`,
		)})

		_, err := cliche.Call(context.Background(), cliche.Dir(dir), "mod.js", "run",
			cliche.Env{Node: cliche.NodeFS}, filepath.Join(dir, "nope.txt"))

		fileErr := requireAs[*cliche.FileError](t, err)
		assert.Equal(t, "ENOENT", fileErr.Code)
	})
}

func TestJavaScriptAPIModuleRequiresOwnFilesAndTakesJSValues(t *testing.T) {
	t.Parallel()
	appDir := writeFiles(t, map[string]string{
		"index.js": lines(
			`const helper = require("./lib/helper");`,
			`const api = require("api");`,
			`exports.run = (fn, box) => api.record(helper.apply(fn, box));`,
		),
		"lib/helper.js": lines(
			`const tag = require("../shared/tag");`,
			`exports.apply = (fn, box) => tag.wrap(fn(box.value, box.when.getUTCFullYear()));`,
		),
		"shared/tag.js": `exports.wrap = (s) => "<" + s + ">";`,
	})
	scriptDir := writeFiles(t, map[string]string{
		"use.js": lines(
			`const kit = require("kit");`,
			`const inline = require("inline");`,
			`exports.run = () => {`,
			`  const fromFS = kit.run((v, year) => v + ":" + year, { value: "ok", when: new Date(Date.UTC(2026, 0, 1)) });`,
			`  const fromText = inline.invoke((x) => x * 2, 21);`,
			`  return [fromFS, fromText];`,
			`};`,
		),
		"cmd.js": lines(
			`const kit = require("kit");`,
			`exports.definition = { short: "Use", long: "Use kit." };`,
			`exports.command = () => kit.run((v) => v.toUpperCase(), { value: "hi", when: new Date(Date.UTC(2026, 0, 1)) });`,
		),
	})

	var recorded recorder
	env := cliche.Env{Modules: map[string]any{
		"api":    object("record", recorded.Func("record", func(args []any) (any, error) { return args[0], nil })),
		"kit":    cliche.JSFS(os.DirFS(appDir), "index.js"),
		"inline": cliche.JS(`exports.invoke = (fn, x) => fn(x);`),
	}}

	got, err := cliche.Call(context.Background(), cliche.Dir(scriptDir), "use.js", "run", env)
	require.NoError(t, err)
	assert.Equal(t, []any{"<ok:2026>", int64(42)}, got)
	require.Len(t, recorded.recorded(), 1)
	assert.Equal(t, call{
		name: "record", args: []any{"<ok:2026>"},
		file: filepath.Join(scriptDir, "use.js"), line: 4, column: 25,
	}, recorded.recorded()[0])

	cmdOutcome := execute(t, cliche.Config{Sources: []cliche.Source{cliche.Dir(scriptDir)}}, env, "cmd")
	require.NoError(t, cmdOutcome.err)
	assert.Equal(t, "<HI>", cmdOutcome.value)
}

func TestErrorThrownInJavaScriptAPIModulePointsToScriptLine(t *testing.T) {
	t.Parallel()
	appDir := writeFiles(t, map[string]string{
		"index.js": lines(
			`const check = require("./check");`,
			`exports.guard = (v) => check.requireNonEmpty(v);`,
			`exports.invoke = (fn) => fn();`,
			`exports.failGo = () => require("raw").fail();`,
		),
		"check.js": lines(
			`exports.requireNonEmpty = (v) => {`,
			`  if (!v) throw new Error("empty value");`,
			`  return v;`,
			`};`,
		),
	})

	tests := []struct {
		name     string
		script   string
		wantLine int
	}{
		{
			name: "throw inside nested file of JSFS API module",
			script: lines(
				`const kit = require("kit");`,
				`exports.run = () => {`,
				`  return kit.guard("");`,
				`};`,
			),
			wantLine: 3,
		},
		{
			name: "throw inside single-string JS API module",
			script: lines(
				`const inline = require("inline");`,
				`exports.run = () => {`,
				`  return inline.fail();`,
				`};`,
			),
			wantLine: 3,
		},
		{
			name: "throw inside script callback passed to JS API module",
			script: lines(
				`const kit = require("kit");`,
				`exports.run = () => kit.invoke(() => {`,
				`  throw new Error("callback fault");`,
				`});`,
			),
			wantLine: 3,
		},
		{
			name: "throw inside JS API module called from a command script",
			script: lines(
				`const kit = require("kit");`,
				`exports.definition = { short: "Run", long: "Run it." };`,
				`exports.command = () => {`,
				`  return kit.guard("");`,
				`};`,
			),
			wantLine: 4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scriptDir := writeFiles(t, map[string]string{"entry.js": tc.script})
			env := cliche.Env{Modules: map[string]any{
				"kit":    cliche.JSFS(os.DirFS(appDir), "index.js"),
				"inline": cliche.JS(`exports.fail = () => { throw new Error("inline fault"); };`),
			}}

			var err error
			if tc.name == "throw inside JS API module called from a command script" {
				err = execute(t, cliche.Config{Sources: []cliche.Source{cliche.Dir(scriptDir)}}, env, "entry").err
			} else {
				_, err = cliche.Call(context.Background(), cliche.Dir(scriptDir), "entry.js", "run", env)
			}

			failed := requireAs[*cliche.ScriptError](t, err)
			assert.Equal(t, [2]any{filepath.Join(scriptDir, "entry.js"), tc.wantLine}, [2]any{failed.File, failed.Line})
		})
	}

	t.Run("app Go error thrown through JS API module comes back as that Go error", func(t *testing.T) {
		t.Parallel()
		scriptDir := writeFiles(t, map[string]string{"entry.js": lines(
			`const kit = require("kit");`,
			`exports.run = () => kit.failGo();`,
		)})
		env := cliche.Env{Modules: map[string]any{
			"kit": cliche.JSFS(os.DirFS(appDir), "index.js"),
			"raw": object("fail", cliche.Func(func(context.Context, ...any) (any, error) {
				return nil, &appError{code: "E_APP", err: errSentinel}
			})),
		}}

		_, err := cliche.Call(context.Background(), cliche.Dir(scriptDir), "entry.js", "run", env)

		assert.ErrorIs(t, err, errSentinel)
	})
}

func TestJavaScriptAPIModuleRefusesInvalidRelativeRequire(t *testing.T) {
	t.Parallel()
	appDir := writeFiles(t, map[string]string{
		"escape.js": `require("../outside");`,
	})
	tests := []struct {
		name   string
		module cliche.Module
	}{
		{name: "JSFS escaping its fs.FS", module: cliche.JSFS(os.DirFS(appDir), "escape.js")},
		{name: "single-string JS requiring a relative file", module: cliche.JS(`require("./other");`)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scriptDir := writeFiles(t, map[string]string{"entry.js": lines(
				`exports.run = () => {`,
				`  require("kit");`,
				`};`,
			)})
			env := cliche.Env{Modules: map[string]any{"kit": tc.module}}

			_, err := cliche.Call(context.Background(), cliche.Dir(scriptDir), "entry.js", "run", env)

			failed := requireAs[*cliche.ScriptError](t, err)
			assert.Equal(t, [2]any{filepath.Join(scriptDir, "entry.js"), 2}, [2]any{failed.File, failed.Line})
		})
	}
}
