package cliche

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"strings"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja_nodejs/buffer"
)

// Node is the part of the Node subset an app gives scripts. Bytes cross the bridge as a Buffer whatever it holds.
type Node uint8

const (
	// NodeFS is require("fs") with its *Sync functions.
	NodeFS Node = 1 << iota
	// NodeFetch is the global fetch: synchronous, GET only.
	NodeFetch
	// NodeBuffer is the global Buffer and require("buffer").
	NodeBuffer
)

// Env is what a run gives a script.
type Env struct {
	// Modules are the values require gives by name: values of the bridge or a Module written in JavaScript.
	Modules map[string]any
	Node    Node
	// Error turns an error of cliche a script may catch (*FetchError) into an error of the app before it is thrown.
	Error func(error) error
}

// Module is an API module written in JavaScript, registered in Env.Modules by name.
type Module struct {
	text   string
	fsys   fs.FS
	entry  string
	fromFS bool
}

// JS is an API module written in JavaScript as a single source string.
func JS(source string) Module {
	return Module{text: source}
}

// JSFS is an API module written in JavaScript in fsys, entered through entry; it requires its own files by relative
// path inside fsys.
func JSFS(fsys fs.FS, entry string) Module {
	return Module{fsys: fsys, entry: path.Clean(entry), fromFS: true}
}

type moduleSpace struct {
	fsys    fs.FS
	text    string
	fromFS  bool
	script  bool
	display func(name string) string
	modules map[string]*goja.Object
}

type engine struct {
	ctx    context.Context
	vm     *goja.Runtime
	env    Env
	source Source
	// file names the entry module of the script source: a fault with no frame of a script is its fault.
	file        string
	script      *moduleSpace
	scriptFiles map[string]bool
	appSpaces   map[string]*moduleSpace
	named       map[string]goja.Value
	// origins are the values of the app as the script holds them: they come back as the same values.
	origins map[*goja.Object]any
	// thrown are the objects thrown for errors of Go: an uncaught one is that error.
	thrown map[*goja.Object]error
	// Taken before any script runs, since a script may replace the globals.
	objectPrototype  *goja.Object
	errorPrototype   *goja.Object
	errorConstructor goja.Value
	dateConstructor  goja.Value
	parseJSON        goja.Callable
	freeze           goja.Callable
	buffer           *buffer.Buffer
	bufferModule     *goja.Object
	fsModule         *goja.Object
	// pending counts what the loop waits for: the calls of Async and the subscriptions to a *Promise it has not settled;
	// it is read and written on the loop only.
	pending int
	// forget drops the subscriptions to a *Promise when the run ends: a pending one would hold the runtime.
	forget []func()
	// work is the goroutines of the calls of Async: Run returns after they end.
	work sync.WaitGroup
	// queue is what goroutines settled, for the loop to run in order; wake tells the loop that there is some.
	mu    sync.Mutex
	queue []func()
	wake  chan struct{}
}

// goja sets no limit of its own, and a runaway recursion would take the memory of the process.
const maxCallStack = 10000

// Run runs the script of c with the call in and returns what its command returned; for a promise, Run runs the loop
// until it settles. An error of the app the script left uncaught is that error; a fault of cliche is one of its error
// types.
func Run(ctx context.Context, c *Command, in Input, env Env) (any, error) {
	return runEngine(ctx, c.source, c.File(), env, func(e *engine) any {
		return e.invoke(c.name, "command", "exports.command", e.arguments(in))
	})
}

// Call runs a module of source and calls export on its module.exports, or module.exports itself when export is empty,
// with args bridged from Go. For a promise, Call runs the loop until it settles. Errors follow the same types as Run.
func Call(ctx context.Context, source Source, name, export string, env Env, args ...any) (any, error) {
	name = path.Clean(name)
	label := "module.exports"
	if export != "" {
		label = "export " + quote(export)
	}
	return runEngine(ctx, source, source.display(name), env, func(e *engine) any {
		values := make([]goja.Value, 0, len(args))
		for _, arg := range args {
			values = append(values, e.toJS(arg))
		}
		return e.invoke(name, export, label, values)
	})
}

func runEngine(ctx context.Context, source Source, file string, env Env, body func(e *engine) any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, &InterruptedError{Cause: context.Cause(ctx)}
	}
	if source.err != nil {
		return nil, unreadableRoot(source, source.err)
	}
	if source.fsys == nil {
		return nil, &ScriptError{Message: "the source of scripts has no files", File: source.name}
	}
	ctx, cancel := context.WithCancel(ctx)
	vm := goja.New()
	vm.SetMaxCallStackSize(maxCallStack)
	e := &engine{
		ctx:              ctx,
		vm:               vm,
		env:              env,
		source:           source,
		file:             file,
		script:           &moduleSpace{fsys: source.fsys, fromFS: true, script: true, display: source.display, modules: map[string]*goja.Object{}},
		scriptFiles:      map[string]bool{},
		appSpaces:        map[string]*moduleSpace{},
		named:            map[string]goja.Value{},
		origins:          map[*goja.Object]any{},
		thrown:           map[*goja.Object]error{},
		objectPrototype:  prototypeOf(vm, "Object"),
		errorPrototype:   prototypeOf(vm, "Error"),
		errorConstructor: vm.Get("Error"),
		dateConstructor:  vm.Get("Date"),
		wake:             make(chan struct{}, 1),
	}
	// Work of Async the script did not wait for is cancelled when it returns, and the run ends with that work.
	defer e.work.Wait()
	defer cancel()
	defer func() {
		for _, forget := range e.forget {
			forget()
		}
	}()
	e.parseJSON, _ = goja.AssertFunction(vm.Get("JSON").ToObject(vm).Get("parse"))
	e.freeze, _ = goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("freeze"))
	e.enableNode()
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt(context.Cause(ctx))
		case <-stopped:
		}
	}()
	var answer any
	err := e.catch(func() { answer = body(e) })
	if err != nil {
		return nil, err
	}
	return answer, nil
}

func prototypeOf(vm *goja.Runtime, class string) *goja.Object {
	return vm.Get(class).ToObject(vm).Get("prototype").ToObject(vm)
}

func (e *engine) enableNode() {
	module := e.vm.NewObject()
	e.set(module, "exports", e.vm.NewObject())
	buffer.Require(e.vm, module)
	e.bufferModule = module.Get("exports").ToObject(e.vm)
	constructor := e.bufferModule.Get("Buffer").ToObject(e.vm)
	// goja_nodejs leaves out Buffer.isBuffer, which scripts written for Node call.
	isBuffer := func(value goja.Value) bool {
		object, isObject := value.(*goja.Object)
		return isObject && object.ExportType() == reflect.TypeOf([]byte(nil)) && e.vm.InstanceOf(object, constructor)
	}
	e.set(constructor, "isBuffer", isBuffer)
	// GetApi finds Buffer as a global, so the global stands while it is taken and goes when the app gives none.
	e.set(e.vm.GlobalObject(), "Buffer", constructor)
	e.buffer = buffer.GetApi(e.vm)
	if e.env.Node&NodeBuffer == 0 {
		e.vm.GlobalObject().Delete("Buffer")
	}
	if e.env.Node&NodeFetch != 0 {
		e.set(e.vm.GlobalObject(), "fetch", e.fetch)
	}
}

func (e *engine) set(object *goja.Object, key string, value any) {
	if err := object.Set(key, value); err != nil {
		panic(err)
	}
}

func (e *engine) define(object *goja.Object, key string, value goja.Value) {
	if err := object.DefineDataProperty(key, value, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE); err != nil {
		panic(err)
	}
}

func (e *engine) invoke(name, export, label string, args []goja.Value) any {
	exported := e.load(e.script, name)
	var run goja.Callable
	if export == "" {
		run, _ = goja.AssertFunction(exported)
	} else if object, isObject := exported.(*goja.Object); isObject {
		run, _ = goja.AssertFunction(object.Get(export))
	}
	if run == nil {
		panic(e.raise(&ScriptError{Message: label + " is no function, and the module is run by calling it",
			File: e.file}))
	}
	returned, err := run(goja.Undefined(), args...)
	if err != nil {
		panic(err)
	}
	if object, isObject := returned.(*goja.Object); isObject && object.ExportType() == promiseType {
		returned = e.await(object.Export().(*goja.Promise), label)
	}
	answer, err := e.fromJS(returned, 0)
	if err != nil {
		panic(e.raise(&ScriptError{Message: "the value " + label + " returned " + err.Error(), File: e.file}))
	}
	return answer
}

var promiseType = reflect.TypeOf((*goja.Promise)(nil))

// await runs the loop until promise settles: what goroutines settled, in order, each followed by the promise jobs of
// goja. A promise that no call of Async and no *Promise is left to settle never settles, which is a fault of the
// script; a rejected one is thrown as the script threw it.
func (e *engine) await(promise *goja.Promise, label string) goja.Value {
	for promise.State() == goja.PromiseStatePending {
		e.mu.Lock()
		jobs := e.queue
		e.queue = nil
		e.mu.Unlock()
		for _, job := range jobs {
			job()
		}
		if len(jobs) > 0 {
			continue
		}
		if e.pending == 0 {
			panic(e.raise(&ScriptError{Message: "the promise " + label + " returned never settles: no call of an " +
				"async function and no promise of the app is left to settle it", File: e.file}))
		}
		select {
		case <-e.wake:
		case <-e.ctx.Done():
			panic(&InterruptedError{Cause: context.Cause(e.ctx)})
		}
	}
	if promise.State() == goja.PromiseStateRejected {
		panic(promise.Result())
	}
	return promise.Result()
}

// post queues job for the loop and never blocks: a goroutine that settles after the run has ended leaves it to no one.
func (e *engine) post(job func()) {
	e.mu.Lock()
	e.queue = append(e.queue, job)
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *engine) arguments(in Input) []goja.Value {
	values := make([]goja.Value, 0, len(in.Args)+1)
	for _, arg := range in.Args {
		values = append(values, e.toJS(arg))
	}
	flags := in.Flags
	if flags == nil {
		flags = NewObject(nil, nil)
	}
	return append(values, e.toJS(flags))
}

// catch turns what the script threw into an error; a stopped script and an overflowed stack pass as panics.
func (e *engine) catch(f func()) (err error) {
	defer func() {
		switch thrown := recover().(type) {
		case nil:
		case error:
			err = e.errorOf(thrown)
		default:
			panic(thrown)
		}
	}()
	if exception := e.vm.Try(f); exception != nil {
		return e.errorOf(exception)
	}
	return nil
}

func (e *engine) errorOf(err error) error {
	var interrupted *goja.InterruptedError
	var overflow *goja.StackOverflowError
	var exception *goja.Exception
	var stopped *InterruptedError
	switch {
	case errors.As(err, &stopped):
		return stopped
	case errors.As(err, &interrupted):
		cause := context.Cause(e.ctx)
		if cause == nil {
			cause = errors.New(interrupted.Error())
		}
		return &InterruptedError{Cause: cause}
	case errors.As(err, &overflow):
		at := e.faultPlace(overflow.Stack())
		at.Message = "RangeError: Maximum call stack size exceeded"
		return at
	case errors.As(err, &exception):
		if object, isObject := exception.Value().(*goja.Object); isObject {
			if known := e.thrown[object]; known != nil {
				return known
			}
		}
		at := e.faultPlace(exception.Stack())
		at.Message = e.describe(exception.Value())
		return at
	}
	panic(err)
}

// String runs the toString of a thrown object, which may throw in turn.
func (e *engine) describe(value goja.Value) string {
	text := "a value with no string form was thrown"
	e.vm.Try(func() { text = value.String() })
	return text
}

// placeIn is the first frame in the script source: native frames and frames of an app's JavaScript module come before
// the line of the script that called them.
func (e *engine) placeIn(stack []goja.StackFrame) *ScriptError {
	for _, frame := range stack {
		if at := frame.Position(); at.Line > 0 && e.scriptFiles[at.Filename] {
			return positioned("", unwrapped(at))
		}
	}
	return &ScriptError{}
}

// faultPlace is the place of an uncaught fault: one goja raises while cliche reads the returned value has no frame of
// the script, and is a fault of the command script.
func (e *engine) faultPlace(stack []goja.StackFrame) *ScriptError {
	at := e.placeIn(stack)
	if at.File == "" {
		at.File = e.file
	}
	return at
}

// The wrapper keeps the lines of the module where they are; only the first line moves right by its length.
const modulePrefix = "(function (exports, require, module) {"

func unwrapped(at file.Position) file.Position {
	if at.Line == 1 {
		at.Column -= len(modulePrefix)
	}
	return at
}

func (e *engine) callerError(message string) *ScriptError {
	at := e.placeIn(e.vm.CaptureCallStack(0, nil))
	at.Message = message
	return at
}

func (e *engine) load(space *moduleSpace, name string) goja.Value {
	if module, loaded := space.modules[name]; loaded {
		return module.Get("exports")
	}
	display := space.display(name)
	var text string
	if space.fromFS {
		if space.fsys == nil {
			panic(e.raise(&ScriptError{Message: fmt.Sprintf("module %s cannot be read: no filesystem", quote(display)),
				File: display}))
		}
		source, err := fs.ReadFile(space.fsys, name)
		if err != nil {
			panic(e.raise(&ScriptError{Message: fmt.Sprintf("module %s cannot be read: %v", quote(display),
				unwrapPath(err)), File: display}))
		}
		text = string(source)
	} else {
		text = space.text
	}
	// The parser takes #! only at the start of the source, which the wrapper moves.
	if strings.HasPrefix(text, "#!") {
		text = "//" + text[2:]
	}
	program, err := parser.ParseFile(nil, display, modulePrefix+text+"\n})", 0)
	if err != nil {
		var list parser.ErrorList
		if errors.As(err, &list) && len(list) > 0 {
			panic(e.raise(positioned("SyntaxError: "+list[0].Message, unwrapped(list[0].Position))))
		}
		panic(e.raise(&ScriptError{Message: err.Error(), File: display}))
	}
	compiled, err := goja.CompileAST(program, true)
	var syntax *goja.CompilerSyntaxError
	if errors.As(err, &syntax) && syntax.File != nil {
		panic(e.raise(positioned("SyntaxError: "+syntax.Message, unwrapped(syntax.File.Position(syntax.Offset)))))
	}
	if err != nil {
		panic(e.raise(&ScriptError{Message: err.Error(), File: display}))
	}
	if space.script {
		e.scriptFiles[display] = true
	}
	wrapper, err := e.vm.RunProgram(compiled)
	if err != nil {
		panic(err)
	}
	module, exports := e.vm.NewObject(), e.vm.NewObject()
	e.set(module, "exports", exports)
	space.modules[name] = module
	call, _ := goja.AssertFunction(wrapper)
	if _, err := call(goja.Undefined(), exports, e.vm.ToValue(e.require(space, name)), module); err != nil {
		delete(space.modules, name)
		panic(err)
	}
	return module.Get("exports")
}

func (e *engine) appSpace(name string, mod Module) *moduleSpace {
	if space, created := e.appSpaces[name]; created {
		return space
	}
	space := &moduleSpace{
		fsys:   mod.fsys,
		text:   mod.text,
		fromFS: mod.fromFS,
		display: func(file string) string {
			if !mod.fromFS {
				return "<" + name + ">"
			}
			return "<" + name + ":" + file + ">"
		},
		modules: map[string]*goja.Object{},
	}
	e.appSpaces[name] = space
	return space
}

func (e *engine) require(space *moduleSpace, from string) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if !goja.IsString(call.Argument(0)) {
			panic(e.vm.NewTypeError("require takes a string"))
		}
		wanted := call.Argument(0).String()
		if value, held := e.env.Modules[wanted]; held {
			if mod, isJS := value.(Module); isJS {
				return e.load(e.appSpace(wanted, mod), mod.entry)
			}
			if module, built := e.named[wanted]; built {
				return module
			}
			module := e.toJS(value)
			e.named[wanted] = module
			return module
		}
		switch {
		case (wanted == "fs" || wanted == "node:fs") && e.env.Node&NodeFS != 0:
			if e.fsModule == nil {
				e.fsModule = e.nodeFS()
			}
			return e.fsModule
		case (wanted == "buffer" || wanted == "node:buffer") && e.env.Node&NodeBuffer != 0:
			return e.bufferModule
		case strings.HasPrefix(wanted, "./"), strings.HasPrefix(wanted, "../"):
			return e.load(space, e.resolve(space, from, wanted))
		}
		panic(e.raise(e.callerError(fmt.Sprintf("require %s names neither a module of the app, a module of Node "+
			"the app gives, nor a module by a path starting with ./ or ../", quote(wanted)))))
	}
}

func (e *engine) resolve(space *moduleSpace, from, wanted string) string {
	if !space.fromFS || space.fsys == nil {
		panic(e.raise(e.callerError(fmt.Sprintf("require %s: the module has no files to require from", quote(wanted)))))
	}
	name := path.Join(path.Dir(from), wanted)
	if !strings.HasSuffix(name, ".js") {
		name += ".js"
	}
	if name == ".." || strings.HasPrefix(name, "../") {
		panic(e.raise(e.callerError(fmt.Sprintf("require %s leaves the source of the module, and a module takes "+
			"files only from its own source", quote(wanted)))))
	}
	source, err := fs.ReadFile(space.fsys, name)
	if err != nil {
		panic(e.raise(e.callerError(fmt.Sprintf("require %s: %v", quote(wanted), unwrapPath(err)))))
	}
	if !space.script || !strings.Contains(string(source), "definition") {
		return name
	}
	program, err := parser.ParseFile(nil, space.display(name), string(source), 0)
	if err == nil && commandLiteral(program) != nil {
		panic(e.raise(e.callerError(fmt.Sprintf("require %s names a command script, and a command calls no other "+
			"command", quote(wanted)))))
	}
	return name
}
