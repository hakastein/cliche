# Changelog

All notable changes are listed here. Versions follow [Semantic Versioning](https://semver.org/).

## v0.4.0 — 2026-12-18

- `Call`: run a library module (or a command script) from a `Source` directly without a declaration or cobra, calling a
  named export or `module.exports` itself with bridged Go arguments. Runs in a fresh runtime with CommonJS, strict mode,
  `require`, `Env.Modules`, `Env.Node`, promises and the loop, context cancellation, and the same error types as `Run`.
- JavaScript API modules: register `Module` values in `Env.Modules` via `JS(source)` or `JSFS(fsys, entry)`. Scripts
  load them with `require(<name>)` and pass JS functions and objects directly without crossing the bridge; `JSFS`
  modules `require` their own files by relative path inside their `fs.FS`. Errors thrown inside a JavaScript API module
  report the first stack frame in the script's source.

## v0.3.0 — 2026-11-21

- Promises in scripts: `async`/`await` and `Promise.all`. A command may return a promise; `Run` runs the loop until it
  settles and returns its value, and a rejected one is an error of the command, as an uncaught exception is.
- `Async`: a function of the API module that runs in a goroutine of its own and gives the script a promise of its
  value; two calls run in parallel. `*Promise`: a promise the app settles from any goroutine with `Settle`.
- Cancelling the context stops the loop with `*InterruptedError`; `Run` cancels work the command did not wait for and
  returns after every `Async` goroutine has ended. `Run` waits for a pending `*Promise` the script holds as for an
  `Async` call; a command promise nothing is left to settle is a `*ScriptError`.

## v0.2.0 — 2026-10-16

- App keys of a declaration: `Config.Keys` registers keys beside `short`, `long`, `args` and `flags`, each with its
  own `Key.Read` and requiredness; the value is read as a pure literal without running the module and lands in
  `Command.Keys` after `Scan`. `Literal` and `LiteralObject` carry the place of every value, and
  `Literal.Errorf` makes a refusal a `*ScriptError` at that place. A key of cliche in `Config.Keys` panics in `Scan`.
- A refusal of an app key, a missing required one or a value `Key.Read` refuses, names the key in backquotes, as
  every refusal of a declaration does.

## v0.1.1 — 2026-10-13

- MIT license.
- README in English, contributing guide, changelog and a runnable package example.

## v0.1.0 — 2026-10-13

- Script sources and catalog: `Config`, `Dir`, `FS`, `DefaultSources`, `Merge`, `Catalog.AddTo`.
- Declarations read without running the module; cobra commands with help, completion and strict parsing.
- goja engine with CommonJS `require`, the Go↔JS bridge and the Node subset (`fs`, `Buffer`, `fetch`).
- Error types `ScriptError`, `UsageError`, `FileError`, `FetchError`, `InterruptedError`.
