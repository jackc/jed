package jed

import "fmt"

// Window functions a host registers (spec/design/builtin-registration.md §3.4 item 5;
// extensibility.md §4.2.10): PostgreSQL's WINDOW functions, whose kernel is called once per row of
// each window partition, in the partition's order, and reads the partition through a window
// accessor (PostgreSQL's WindowObject): the partition's row count and the current position, an
// argument's value at a row picked relative to the current row, the partition's head or tail, or the
// current row's frame, the peer groups, and state kept for the partition. The window stage already
// holds every partition's rows (window.md §5.2), so the accessor holds nothing more than jed's own
// lag and first_value do: each argument value read is evaluated once per row and kept for the rest
// of the partition, charged to query memory as their operand caches are.
//
// A window function is called only with OVER. Its strictness has no effect: the kernel reads NULL
// arguments as values, as PostgreSQL calls a window function whatever its proisstrict. Each row
// charges window_result plus the declared cost, guarded; each argument value the kernel reads
// charges one window_frame_step.

// WindowSeek is where a [HostWindow] read counts its offset from: PostgreSQL's WINDOW_SEEK_CURRENT,
// WINDOW_SEEK_HEAD and WINDOW_SEEK_TAIL.
type WindowSeek uint8

const (
	// WindowSeekCurrent counts from the current row: offset -1 is the row before it.
	WindowSeekCurrent WindowSeek = iota
	// WindowSeekHead counts from the first row (of the partition, or of the frame): offset 0 is it.
	WindowSeekHead
	// WindowSeekTail counts back from the last row (of the partition, or of the frame): offset 0 is
	// it, -1 the row before it.
	WindowSeekTail
)

// HostWindowKernel computes a window function's value for the current row of a partition. The
// engine calls it once per row, partition by partition, each partition's rows in the window's
// order (its ORDER BY, then the primary key). w reads the partition: the arguments' values at other
// rows, the peer groups and, for a function declared frame-sensitive, the current row's frame. ctx
// is the call's context ([HostContext]): Charge, the session inputs the volatility permits,
// NumArgs, ArgType and ResultType read as for a scalar function. The result is checked against the
// function's result type as a scalar function's is. Neither ctx nor w may be kept after the call.
type HostWindowKernel func(ctx *HostContext, w *HostWindow) (Value, error)

// NewHostWindowFunction returns a window function, PostgreSQL's CREATE FUNCTION … WINDOW: a call
// f(args) OVER (…) computes each row's value with kernel, which reads the arguments through its
// [HostWindow]. It is called only with OVER: without one it fails with SQLSTATE 42809, as a
// built-in window function does. It starts as [NewHostFunction] does — volatile, cost 1 — and not
// frame-sensitive ([HostFunction.WithFrameSensitive]). Its strictness is recorded but has no
// effect, as in PostgreSQL. The cost is charged per row. Named parameters, defaults and VARIADIC
// work as for a scalar function; a prepare hook or a size-scaled cost fails registration with
// SQLSTATE 0A000.
func NewHostWindowFunction(name string, argTypes []string, resultType string, kernel HostWindowKernel) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		windowKernel: kernel,
	}
}

// WithFrameSensitive declares whether a window function's value depends on the current row's frame
// (default false) and returns f. Only a frame-sensitive function reads its frame
// ([HostWindow.ArgInFrame], [HostWindow.FrameBounds]; SQLSTATE 0A000 otherwise); for any other the
// frame clause is ignored, as PostgreSQL's row_number ignores it. Declaring it on a function that is
// not a window function fails registration with SQLSTATE 22023.
func (f *HostFunction) WithFrameSensitive(sensitive bool) *HostFunction {
	f.frameSensitive, f.frameDeclared = sensitive, true
	return f
}

// NewWindowKernel is like [NewKernel] for a window kernel, as [NewHostWindowFunction] is for a host
// function: CREATE FUNCTION f(…) RETURNS t WINDOW LANGUAGE internal AS 'name' binds it, and a
// definition without WINDOW does not (SQLSTATE 22023), nor does WINDOW bind any other kernel.
func NewWindowKernel(name string, args []KernelSlot, result KernelSlot, fn HostWindowKernel) *Kernel {
	return &Kernel{name: name, args: append([]KernelSlot{}, args...), result: result, volatility: VolatilityVolatile, strict: true, traps: true, cost: 1, windowKernel: fn}
}

// WithFrameSensitive declares whether a window kernel's value depends on the current row's frame
// (default false) and returns k, as [HostFunction.WithFrameSensitive]. It has no SQL spelling: a
// definition's facts are its kernel's.
func (k *Kernel) WithFrameSensitive(sensitive bool) *Kernel {
	k.frameSensitive, k.frameDeclared = sensitive, true
	return k
}

// hostWindowInfo is a window function's kernel and declared frame sensitivity.
type hostWindowInfo struct {
	kernel         HostWindowKernel
	frameSensitive bool
}

// resolveHostWindow completes a host function's entry with its window kernel (resolveHostFunction's
// last step): frame sensitivity on another function is 22023; a prepare hook or a size-scaled cost
// on a window function 0A000.
func resolveHostWindow(f *HostFunction, entry *hostFuncEntry) error {
	if f.windowKernel == nil {
		if f.frameDeclared {
			return newError(InvalidParameterValue, "host function "+f.name+": only a window function is frame-sensitive")
		}
		return nil
	}
	if f.prepare != nil {
		return newError(FeatureNotSupported, "host function "+f.name+": a window function cannot have a prepare hook")
	}
	if f.perByte != 0 {
		return newError(FeatureNotSupported, "host function "+f.name+": a window function cannot have a size-scaled cost")
	}
	entry.window = &hostWindowInfo{kernel: f.windowKernel, frameSensitive: f.frameSensitive}
	return nil
}

// checkWindowKernel is RegisterKernel's window rules: frame sensitivity on another kernel is 22023;
// a prepare hook or a size-scaled cost on a window kernel 0A000.
func checkWindowKernel(k *Kernel) error {
	if k.windowKernel == nil {
		if k.frameDeclared {
			return newError(InvalidParameterValue, "kernel "+k.name+": only a window kernel is frame-sensitive")
		}
		return nil
	}
	if k.prepare != nil {
		return newError(FeatureNotSupported, "kernel "+k.name+": a window kernel cannot have a prepare hook")
	}
	if k.perByte != 0 {
		return newError(FeatureNotSupported, "kernel "+k.name+": a window kernel cannot have a size-scaled cost")
	}
	return nil
}

// ---- resolution ---------------------------------------------------------------------------------

// resolveHostWindowCall resolves a window call f(…) OVER (…) against the window functions of its
// name, as a scalar call resolves against the scalar ones (exact signature, argument coercion, the
// bare-literal retry, named notation and defaults), its arguments in sub (the window arguments'
// context, window.md §5.1). PostgreSQL's f(*) calls a window function of no arguments. It returns
// the call node, whose sargs are the arguments in parameter order (the window stage evaluates them
// at the rows the kernel reads), or ok=false when no function of the name takes the call.
func resolveHostWindowCall(s *scope, fc *funcCallExpr, sub *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	if fc.Star {
		cp := *fc
		cp.Star, cp.Args, cp.ArgNames = false, nil, nil
		fc = &cp
	}
	if err := checkNamedCall(fc); err != nil {
		return nil, resolvedType{}, false, err
	}
	reg := hostRegistryOf(s)
	forms := reg.callFormsOf(fc.Name, len(fc.Args), fc.ArgNames, fc.Variadic, funcKindWindow)
	if len(forms) == 0 {
		return nil, resolvedType{}, false, nil
	}
	rargs := make([]*rExpr, len(fc.Args))
	tys := make([]resolvedType, len(fc.Args))
	for i, a := range fc.Args {
		r, t, err := resolveArg(s, *a, nil, sub, params)
		if err != nil {
			return nil, resolvedType{}, false, err
		}
		rargs[i], tys[i] = r, t
	}
	if k, ok := hostExactSigMatch(formSigs(forms), formIndexes(forms), tys); ok {
		r, t, err := finishHostCall(s, fc, &forms[k], rargs, nil, false, params)
		return r, t, err == nil, err
	}
	if r, t, ok, err := resolveCoercedCallWith(s, fc, forms, false, false, rargs, tys, sub, params); err != nil || ok {
		return r, t, ok, err
	}
	if literals := bareStringLiterals(fc.Args); literals != nil {
		return resolveHostLiteralCall(s, fc, forms, rargs, tys, literals, false, sub, params)
	}
	return nil, resolvedType{}, false, nil
}

// hostWindowNoMatch is the error of a window call no window function of its name takes.
func hostWindowNoMatch(s *scope, fc *funcCallExpr) error {
	if namedCall(fc.ArgNames) {
		return hostRegistryOf(s).namedCallNoMatch(fc)
	}
	return noFuncOverload(fc.Name)
}

// windowRequiresOver is a window function called without OVER (PostgreSQL's 42809).
func windowRequiresOver(name string) error {
	return newError(WrongObjectType, fmt.Sprintf("window function %s requires an OVER clause", name))
}

// ---- execution ----------------------------------------------------------------------------------

// HostWindow is a window function's view of its partition, PostgreSQL's WindowObject: valid only
// during one kernel call. Positions are 0-based within the partition, in its order. A method that
// fails returns an error the kernel must return; the call fails with it even if the kernel does not.
type HostWindow struct {
	ctx     *HostContext
	fn      *hostFuncEntry
	rows    []storedRow
	ordered []int
	args    []*rExpr
	sigs    []hostSigType
	env     *evalEnv
	m       *costMeter
	peers   *frameCtx
	frame   *resolvedFrame
	exclude frameExclusion
	// vals[a][p] is argument a's value at position p, evaluated the first time a read reaches it
	// (have[a][p]); cache holds their query-memory charge, released when the partition is done.
	vals  [][]Value
	have  [][]bool
	cache *stateCharge
	pos   int
	// lo and hi are the current row's frame [lo, hi), computed at its first frame read (framed).
	lo, hi int
	framed bool
	state  any
}

// runHostWindow computes host window function spec's value for every row of one sorted partition
// (ordered: row indices in the window's order) into results. Each row charges window_result plus
// the declared cost, guarded, before its kernel call; the kernel's reads charge their own.
func runHostWindow(spec *windowSpec, rows []storedRow, ordered []int, collKeys [][][]byte, results []Value, env *evalEnv, m *costMeter) error {
	call := spec.host
	fn := call.hostEntry(env.exec.session.env.hosts)
	w := &HostWindow{
		fn: fn, rows: rows, ordered: ordered, args: spec.args, sigs: call.hostArgs, env: env, m: m,
		peers: newFrameCtx(ordered, rows, spec.order, collKeys), frame: spec.frame, exclude: newFrameExclusion(spec.frame),
		vals: make([][]Value, len(spec.args)), have: make([][]bool, len(spec.args)), cache: m.stateCharge(),
	}
	defer w.cache.releaseAll()
	var ctx HostContext
	for pos := range ordered {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.WindowResult + call.hostCost)
		if err := m.Guard(); err != nil {
			return err
		}
		w.pos, w.framed = pos, false
		ctx.bindFunc(fn, env.exec, env.rng, m, call.hostColl, call.hostInfo, false)
		w.ctx = &ctx
		out, err := fn.window.kernel(&ctx, w)
		if err == nil {
			err = ctx.unreported()
		}
		if err != nil {
			return err
		}
		if err := m.Poll(); err != nil {
			return err
		}
		if out, err = call.checkHostOut(fn, out); err != nil {
			return err
		}
		results[ordered[pos]] = out
	}
	return nil
}

// fail records err as the call's failure and returns it.
func (w *HostWindow) fail(err error) error { return w.ctx.fail(err) }

// misuse is a 22023 failure of a window accessor call.
func (w *HostWindow) misuse(msg string) error {
	return w.fail(newError(InvalidParameterValue, "host function "+w.fn.name+": "+msg))
}

// PartitionRowCount is the number of rows in the current partition (PostgreSQL's
// WinGetPartitionRowCount).
func (w *HostWindow) PartitionRowCount() int64 { return int64(len(w.ordered)) }

// CurrentPosition is the current row's position in its partition, 0 for the first row (PostgreSQL's
// WinGetCurrentPosition).
func (w *HostWindow) CurrentPosition() int64 { return int64(w.pos) }

// ArgCurrent returns argument arg's value (0-based) at the current row (PostgreSQL's
// WinGetFuncArgCurrent). It charges one window_frame_step.
func (w *HostWindow) ArgCurrent(arg int) (Value, error) {
	return w.read(arg, w.pos)
}

// ArgInPartition returns argument arg's value (0-based) at the row offset rows from seek — the
// current row, the partition's first row (offset ≥ 0) or its last row (offset ≤ 0) — and ok=true;
// a row outside the partition gives NULL and ok=false (PostgreSQL's WinGetFuncArgInPartition and its
// isout). A row read charges one window_frame_step. An argument out of range or an unknown seek fails
// with SQLSTATE 22023.
func (w *HostWindow) ArgInPartition(arg int, offset int64, seek WindowSeek) (Value, bool, error) {
	np := int64(len(w.ordered))
	var base int64
	switch seek {
	case WindowSeekCurrent:
		base = int64(w.pos)
	case WindowSeekHead:
		base = 0
	case WindowSeekTail:
		base = np - 1
	default:
		return NullValue(), false, w.misuse(fmt.Sprintf("unknown window seek %d", seek))
	}
	if err := w.checkArg(arg); err != nil {
		return NullValue(), false, err
	}
	if offset < -np || offset > np {
		return NullValue(), false, nil
	}
	p := base + offset
	if p < 0 || p >= np {
		return NullValue(), false, nil
	}
	v, err := w.read(arg, int(p))
	return v, err == nil, err
}

// ArgInFrame returns argument arg's value (0-based) at the row offset rows from the start
// (WindowSeekHead, offset ≥ 0) or the end (WindowSeekTail, offset ≤ 0) of the current row's frame,
// counting only the rows its EXCLUDE clause keeps, and ok=true; a row outside the frame gives NULL
// and ok=false (PostgreSQL's WinGetFuncArgInFrame). A row read charges one window_frame_step. Only a
// frame-sensitive function reads its frame (SQLSTATE 0A000 otherwise); WindowSeekCurrent, which
// PostgreSQL does not support here either, an unknown seek or an argument out of range is 22023.
func (w *HostWindow) ArgInFrame(arg int, offset int64, seek WindowSeek) (Value, bool, error) {
	if err := w.needFrame(); err != nil {
		return NullValue(), false, err
	}
	if seek != WindowSeekHead && seek != WindowSeekTail {
		return NullValue(), false, w.misuse(fmt.Sprintf("window seek %d is not supported for a frame read: use the frame's head or tail", seek))
	}
	if err := w.checkArg(arg); err != nil {
		return NullValue(), false, err
	}
	p, ok, err := w.frameRow(offset, seek)
	if err != nil || !ok {
		return NullValue(), false, err
	}
	v, err := w.read(arg, p)
	return v, err == nil, err
}

// FrameBounds returns the current row's frame as partition positions [start, end), before its
// EXCLUDE clause drops any row (ArgInFrame skips those); an empty frame has end == start. With no frame clause the frame is the
// default: through the current row's last peer with an ORDER BY, the whole partition without. Only
// a frame-sensitive function reads its frame (SQLSTATE 0A000 otherwise).
func (w *HostWindow) FrameBounds() (start, end int64, err error) {
	if err := w.needFrame(); err != nil {
		return 0, 0, err
	}
	return int64(w.lo), int64(w.hi), nil
}

// PeerGroup returns the current row's peer group as partition positions [start, end): the rows equal
// to it on the window's ORDER BY, the whole partition when it has none (window.md §3).
func (w *HostWindow) PeerGroup() (start, end int64) {
	return int64(w.peers.peerStart[w.pos]), int64(w.peers.peerEnd[w.pos])
}

// RowsArePeers reports whether the rows at partition positions a and b are peers — equal on the
// window's ORDER BY (PostgreSQL's WinRowsArePeers). A position outside the partition fails with
// SQLSTATE 22023.
func (w *HostWindow) RowsArePeers(a, b int64) (bool, error) {
	np := int64(len(w.ordered))
	if a < 0 || a >= np || b < 0 || b >= np {
		return false, w.misuse(fmt.Sprintf("position %d or %d is outside the partition of %d rows", a, b, np))
	}
	return w.peers.groupOf[a] == w.peers.groupOf[b], nil
}

// PartitionState returns the value SetPartitionState last stored during the current partition, nil
// at its first row (PostgreSQL's WinGetPartitionLocalMemory).
func (w *HostWindow) PartitionState() any { return w.state }

// SetPartitionState stores v for the kernel's later calls in the current partition; the next
// partition starts with none.
func (w *HostWindow) SetPartitionState(v any) { w.state = v }

// checkArg refuses an argument index out of range (22023).
func (w *HostWindow) checkArg(arg int) error {
	if arg < 0 || arg >= len(w.args) {
		return w.misuse(fmt.Sprintf("argument %d is out of range: the call has %d", arg, len(w.args)))
	}
	return nil
}

// needFrame refuses a frame read by a function not declared frame-sensitive (0A000), and computes the
// current row's frame bounds at its first frame read.
func (w *HostWindow) needFrame() error {
	if !w.fn.window.frameSensitive {
		return w.fail(newError(FeatureNotSupported, "host function "+w.fn.name+" reads its frame, which only a frame-sensitive window function may read"))
	}
	if !w.framed {
		lo, hi, err := w.peers.bounds(w.pos, w.frame)
		if err != nil {
			return w.fail(err)
		}
		// An empty frame is [lo, lo), whatever bound passed the other.
		w.lo, w.hi, w.framed = lo, max(hi, lo), true
	}
	return nil
}

// frameRow is the partition position of the frame row offset rows from seek, counting only the rows
// the EXCLUDE clause keeps (PostgreSQL's WinGetFuncArgInFrame): the excluded rows are at most two
// ranges of the current row's peer group, so the position is computed, not walked.
func (w *HostWindow) frameRow(offset int64, seek WindowSeek) (int, bool, error) {
	lo, hi := w.lo, w.hi
	var ex [2][2]int
	n := 0
	add := func(a, b int) {
		a, b = max(a, lo), min(b, hi)
		if a < b {
			ex[n] = [2]int{a, b}
			n++
		}
	}
	ps, pe := w.peers.peerStart[w.pos], w.peers.peerEnd[w.pos]
	switch w.exclude {
	case frameExcludeCurrentRow:
		add(w.pos, w.pos+1)
	case frameExcludeGroup:
		add(ps, pe)
	case frameExcludeTies:
		add(ps, w.pos)
		add(w.pos+1, pe)
	}
	kept := int64(hi - lo)
	for i := range n {
		kept -= int64(ex[i][1] - ex[i][0])
	}
	k := offset
	if seek == WindowSeekTail {
		if offset > 0 || offset < -kept {
			return 0, false, nil
		}
		k = kept - 1 + offset
	}
	if k < 0 || k >= kept {
		return 0, false, nil
	}
	p := lo + int(k)
	for i := range n {
		if p >= ex[i][0] {
			p += ex[i][1] - ex[i][0]
		}
	}
	return p, true, nil
}

// read is argument arg's value at partition position p: evaluated against that row the first time
// and kept for the partition, its query memory charged as an operand cache's (memory.md §6.8), and
// converted to the parameter's declared type as a scalar call's argument is. Each read charges one
// window_frame_step, guarded.
func (w *HostWindow) read(arg, p int) (Value, error) {
	if err := w.checkArg(arg); err != nil {
		return NullValue(), err
	}
	w.m.Charge(costs.WindowFrameStep)
	if err := w.m.Guard(); err != nil {
		return NullValue(), w.fail(err)
	}
	if w.vals[arg] == nil {
		w.vals[arg] = make([]Value, len(w.ordered))
		w.have[arg] = make([]bool, len(w.ordered))
	}
	if !w.have[arg][p] {
		v, err := w.args[arg].eval(w.rows[w.ordered[p]], w.env, w.m)
		if err != nil {
			return NullValue(), w.fail(err)
		}
		if arg < len(w.sigs) {
			if c, ok := coerceSigArg(w.sigs[arg], v); ok {
				v = c
			}
		}
		if w.cache.active() {
			if err := w.cache.reserve(w.m, memValueBytes(v)); err != nil {
				return NullValue(), w.fail(err)
			}
		}
		w.vals[arg][p], w.have[arg][p] = v, true
	}
	return w.vals[arg][p], nil
}
