package vm

import (
	"errors"
	"math/big"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

const ControlDataAllArgs = -1
const CP = -1

type Register struct {
	C  [4]Continuation
	D  [2]*cell.Cell
	C7 tuple.Tuple
}

func (r *Register) AdjustWith(r2 *Register) {
	for i := 0; i < 4; i++ {
		if IsNullContinuation(r2.C[i]) {
			continue
		}
		r.C[i] = r2.C[i]
	}
	for i := 0; i < 2; i++ {
		if r2.D[i] == nil {
			continue
		}
		r.D[i] = r2.D[i]
	}
	if !r2.C7.IsNull() {
		r.C7 = r2.C7
	}
}

// preclearWith matches ControlRegs::operator&=: registers present in save are
// cleared before a complex continuation starts moving its stack. The caller
// uses it only on a post-validation failure; on success AdjustWith immediately
// overwrites the same slots, so avoiding the redundant loop keeps the hot path
// unchanged.
func (r *Register) preclearWith(save *Register) {
	for i := 0; i < 4; i++ {
		if !IsNullContinuation(save.C[i]) {
			r.C[i] = nil
		}
	}
	for i := 0; i < 2; i++ {
		if save.D[i] != nil {
			r.D[i] = nil
		}
	}
	if !save.C7.IsNull() {
		r.C7 = tuple.Tuple{}
	}
}

func (r *Register) Get(i int) any {
	if uint(i) < 4 {
		if IsNullContinuation(r.C[i]) {
			// ControlRegs::get preserves the t_vmcont tag even when its Ref is
			// null. This differs from the ordinary TVM null stack value.
			return nullContinuationValue
		}
		return r.C[i]
	}
	if i >= 4 && i < 6 {
		return r.D[i-4]
	}
	if i == 7 {
		return r.C7
	}
	return Null{}
}

func (r *Register) Copy() Register {
	rg := Register{}
	for i := 0; i < 4; i++ {
		if IsNullContinuation(r.C[i]) {
			continue
		}
		rg.C[i] = r.C[i]
	}
	for i := 0; i < 2; i++ {
		rg.D[i] = r.D[i]
	}
	rg.C7 = r.C7.Copy()
	return rg
}

func (r *Register) Define(i int, val any) bool {
	if i < 0 {
		return false
	}

	if i < 4 {
		c, ok := val.(Continuation)
		if !ok || IsNullContinuation(c) {
			return false
		}
		if !IsNullContinuation(r.C[i]) {
			return false
		}

		r.C[i] = c
		return true
	}

	if i < 6 {
		if r.D[i-4] != nil {
			return false
		}

		return r.Set(i, val)
	}

	if i == 7 {
		c, ok := val.(tuple.Tuple)
		if !ok || c.IsNull() {
			return false
		}

		if r.C7.IsNull() {
			r.C7 = c
		}
		return true
	}

	return false
}

func (r *Register) Set(i int, val any) bool {
	if i < 0 {
		return false
	}

	if i < 4 {
		c, ok := val.(Continuation)
		if !ok || IsNullContinuation(c) {
			return false
		}

		r.C[i] = c
		return true
	}

	if i < 6 {
		c, ok := val.(*cell.Cell)
		if !ok || c == nil {
			return false
		}

		r.D[i-4] = c
		return true
	}

	if i == 7 {
		c, ok := val.(tuple.Tuple)
		if !ok || c.IsNull() {
			return false
		}

		r.C7 = c
		return true
	}

	return false
}

type ControlData struct {
	Save    Register
	Stack   *Stack
	NumArgs int
	CP      int
}

type CommittedState struct {
	Data      *cell.Cell
	Actions   *cell.Cell
	Committed bool
}

type State struct {
	GlobalVersion int
	CP            int
	CurrentCode   *cell.Slice
	Reg           Register
	Gas           Gas
	Cells         CellManager
	Libraries     []*cell.Cell
	libraryCache  map[cell.Hash]*cell.Cell
	libraryLoads  *libraryLoadState
	// OnCellLoad observes the first load of every cell in this execution, with
	// the cell in hand. Gas already has to distinguish a first load from a
	// repeat, so the machine knows this exactly; a collator hangs its proof
	// recorder here to catch reads that reached the VM through a cell that had
	// lost the recording trace. RUNVM children report to the same observer, and
	// a child with isolated gas counts first loads anew, so the observer can see
	// a cell more than once.
	OnCellLoad             func(*cell.Cell)
	Stack                  *Stack
	Steps                  uint64
	TraceHook              TraceHook
	SignatureCheckCounter  uint64
	GetExtraBalanceCounter uint64
	Committed              CommittedState
	childRunner            ChildRunner
	Ed25519Key             *PreparedEd25519Key

	// The sub-word fields are grouped so their alignment tails are spent once
	// rather than once each. Scattered among the pointers they cost seven bytes
	// of padding apiece, which is what used to keep this struct one field away
	// from its allocator class.
	maxLibraryLoads             uint32
	maxDataDepth                uint16
	Historical                  HistoricalConfig
	hasMaxLibraryLoads          bool
	libraryLookupSandboxed      bool
	StopOnAccept                bool
	SignatureCheckAlwaysSucceed bool

	// currentCodeOwned reports that CurrentCode points at a slice owned
	// exclusively by this State: a scratch reused across continuation jumps.
	// It must be false whenever the pointer escaped into a continuation
	// (Call/CallArgs/ExtractCurrentContinuation) or came from a caller, so
	// the next jump allocates a fresh slice instead of overwriting in place.
	currentCodeOwned bool

	// c7Isolated reports that mutable cursor values nested in Reg.C7 were
	// snapshotted for this State. Gas trace attachment is intentionally lazy.
	c7Isolated bool
}

var ErrStopOnAccept = errors.New("stop on accept")

var sharedEmptyCell = cell.BeginCell().EndCell()

func emptyCell() *cell.Cell {
	return sharedEmptyCell
}

func IsSuccessExitCode(code int64) bool {
	return code == 0 || code == 1
}

func NewExecutionState(globalVersion int, gas Gas, data *cell.Cell, c7 tuple.Tuple, stack *Stack, libraries ...*cell.Cell) *State {
	if data == nil {
		data = emptyCell()
	}
	if c7.IsNull() {
		c7 = tuple.NewTupleValue()
	}

	return &State{
		GlobalVersion: globalVersion,
		Gas:           gas,
		maxDataDepth:  MaxDataDepth,
		Reg: Register{
			C: [4]Continuation{
				quitCont0,
				quitCont1,
				&ExcQuitContinuation{},
				quitContUnknown,
			},
			D: [2]*cell.Cell{
				data,
				emptyCell(),
			},
			C7: c7,
		},
		Stack:     stack,
		Libraries: append([]*cell.Cell{}, libraries...),
	}
}

type OPGetter func() OP
type GasPricedOp interface {
	InstructionBits() int64
}
type VersionedOp interface {
	MinGlobalVersion() int
}
type OP interface {
	GetPrefixes() []*cell.Slice
	Deserialize(code *cell.Slice) error
	Serialize() *cell.Builder
	SerializeText() string
	Interpret(state *State) error
}

var List []OPGetter

var ErrCorruptedOpcode = errors.New("corrupted opcode")

const MaxDataDepth = 512

func (s *State) SetMaxLibraryLoads(limit uint32) {
	s.maxLibraryLoads = limit
	s.hasMaxLibraryLoads = true
}

// MissingLibrary returns the hash from the most recent library lookup that
// searched every registered collection without finding a matching cell. A
// successful lookup and a lookup refused by the load limit leave it intact.
// The hash is allocated lazily, keeping no-miss states in their original class.
// Once returned, its snapshot remains stable across later misses.
// Returning the stored pointer lets ExecutionResult reuse that allocation.
func (s *State) MissingLibrary() *cell.Hash {
	if s.libraryLoads == nil || !s.libraryLoads.hasMissing {
		return nil
	}
	s.libraryLoads.missingExposed = true
	return &s.libraryLoads.missingLibrary
}

func (s *State) SetMaxDataDepth(depth uint16) {
	s.maxDataDepth = depth
}

func (s *State) InitForExecution() {
	s.Cells.Init(s)
	trace := s.Cells.Trace()
	if s.Stack != nil {
		s.Stack.SetTrace(trace)
	}
	if !s.c7Isolated {
		// Internally constructed C7 values use the trace binding ID as an
		// ownership token: their mutable leaves were already copied and bound.
		// This is the same trust contract used by bindTupleTrace and avoids
		// rebuilding the message-emulation context immediately after creation.
		if !s.Reg.C7.HasBindingID(trace) {
			s.Reg.C7 = snapshotTupleValue(s.Reg.C7)
		}
		s.c7Isolated = true
	}
}

func (s *State) effectiveGlobalVersion() int {
	return s.GlobalVersion
}

func (s *State) PrepareExecution(code *cell.Slice) {
	s.InitForExecution()
	if code != nil {
		s.CurrentCode = code.SetTrace(cell.CombineTraces(code.Trace(), s.Cells.Trace()))
		// the caller may keep a reference to code, it is not ours to overwrite
		s.currentCodeOwned = false
	}
}

type ChildRunner func(*State) (int64, error)

func (s *State) SetChildRunner(fn ChildRunner) {
	s.childRunner = fn
}

func (s *State) prepareChildForRun(child *State) error {
	if child == nil {
		return vmerr.Error(vmerr.CodeFatal, "child state is nil")
	}
	if s.childRunner == nil {
		return vmerr.Error(vmerr.CodeFatal, "child runner is not configured")
	}
	child.GlobalVersion = s.GlobalVersion
	child.Historical = s.Historical
	child.GetExtraBalanceCounter = s.GetExtraBalanceCounter
	child.TraceHook = s.TraceHook
	child.OnCellLoad = s.OnCellLoad
	child.SignatureCheckAlwaysSucceed = s.SignatureCheckAlwaysSucceed
	child.Ed25519Key = s.Ed25519Key
	if len(child.Libraries) == 0 && len(s.Libraries) > 0 {
		child.Libraries = append([]*cell.Cell{}, s.Libraries...)
	}
	child.maxLibraryLoads = s.maxLibraryLoads
	child.hasMaxLibraryLoads = s.hasMaxLibraryLoads
	child.maxDataDepth = s.maxDataDepth
	if s.hasMaxLibraryLoads {
		// Missing-result state stays private between parent and child.
		// Only the unique-attempt set is shared, matching the reference
		// transaction-wide load limit.
		s.shareLibraryLoadsWith(child)
	}
	child.childRunner = s.childRunner
	child.PrepareExecution(child.CurrentCode)
	return nil
}

func (s *State) runChildRaw(child *State) (int64, error) {
	if err := s.prepareChildForRun(child); err != nil {
		return 0, err
	}
	exitCode, err := s.childRunner(child)
	s.GetExtraBalanceCounter = child.GetExtraBalanceCounter
	return exitCode, err
}

func (s *State) RunChild(child *State) (int64, error) {
	if err := s.prepareChildForRun(child); err != nil {
		return 0, err
	}
	exitCode, err := s.childRunner(child)
	s.GetExtraBalanceCounter = child.GetExtraBalanceCounter
	if err != nil {
		if _, ok := vmerr.ErrorCode(err); ok {
			return exitCode, nil
		}
		return 0, err
	}
	return exitCode, nil
}

func (s *State) ConsumeGas(amount int64) error {
	if !s.checkGasOnConsume() {
		if amount < 0 {
			return vmerr.Error(vmerr.CodeRangeCheck, "negative gas amount")
		}
		s.Gas.Remaining -= amount
		return nil
	}
	return s.Gas.Consume(amount)
}

func (s *State) consumeGasChecked(amount int64) error {
	return s.Gas.Consume(amount)
}

func (s *State) checkGasOnConsume() bool {
	return s.GlobalVersion >= 4
}

func (s *State) CheckGas() error {
	if err := s.Cells.PendingError(); err != nil {
		return err
	}
	return s.Gas.Check()
}

func (s *State) ConsumeFreeGas(amount int64) {
	s.Gas.ConsumeFree(amount)
}

func (s *State) FlushFreeGas() error {
	return s.Gas.FlushFree()
}

func (s *State) RegisterSignatureCheckCall() error {
	if !s.checkGasOnConsume() {
		return nil
	}

	s.SignatureCheckCounter++
	if s.SignatureCheckCounter > SignatureCheckFreeCount {
		return s.ConsumeGas(SignatureCheckGasPrice)
	}
	s.ConsumeFreeGas(SignatureCheckGasPrice)
	return nil
}

func (s *State) RegisterGetExtraBalanceCall() bool {
	s.GetExtraBalanceCounter++
	return s.GetExtraBalanceCounter <= GetExtraBalanceCheapCount
}

// RegisterCellLoadFree marks cl as loaded without charging gas and reports
// whether it is the first load.
func (s *State) RegisterCellLoadFree(cl *cell.Cell) bool {
	s.Cells.Init(s)
	if !s.Cells.loaded.add(cl.HashKey()) {
		return false
	}
	if s.OnCellLoad != nil {
		s.OnCellLoad(cl)
	}
	return true
}

func (s *State) ConsumeStackGasLen(depth int) error {
	amt := int64(depth)
	if amt < FreeStackDepth {
		amt = FreeStackDepth
	}
	return s.ConsumeGas((amt - FreeStackDepth) * StackEntryGasPrice)
}

func (s *State) ConsumeStackGas(stk *Stack) error {
	if stk == nil {
		return nil
	}
	return s.ConsumeStackGasLen(stk.Len())
}

func (s *State) ConsumeTupleGasLen(length int) error {
	if length < 0 {
		return vmerr.Error(vmerr.CodeRangeCheck, "negative tuple length")
	}
	return s.ConsumeGas(int64(length) * TupleEntryGasPrice)
}

func (s *State) PushTupleCharged(t tuple.Tuple) error {
	if err := s.ConsumeTupleGasLen(t.Len()); err != nil {
		return err
	}
	return s.Stack.PushTuple(t)
}

func (s *State) SetC7(t tuple.Tuple) error {
	if t.IsNull() {
		return vmerr.Error(vmerr.CodeTypeCheck, "c7 is null")
	}
	s.Cells.Init(s)
	s.Reg.C7 = bindTupleTrace(t, s.Cells.Trace())
	s.c7Isolated = true
	return nil
}

func (s *State) UpdateC7(fn func(tuple.Tuple) (tuple.Tuple, error)) error {
	current := bindTupleTrace(s.Reg.C7, s.Cells.Trace())
	next, err := fn(current.Copy())
	if err != nil {
		return err
	}
	return s.SetC7(next)
}

func (s *State) GetParam(idx int) (any, error) {
	params, err := s.Reg.C7.Index(0)
	if err != nil {
		return nil, err
	}

	p, ok := params.(tuple.Tuple)
	if !ok || p.IsNull() || p.Len() > 255 {
		return nil, vmerr.Error(vmerr.CodeTypeCheck)
	}

	v, err := p.Index(idx)
	if err != nil {
		return nil, err
	}

	return bindClonedValueTrace(v, s.Cells.Trace()), nil
}

func (s *State) GetUnpackedConfigTuple() (tuple.Tuple, error) {
	v, err := s.GetParam(14)
	if err != nil {
		return tuple.Tuple{}, err
	}
	t, ok := v.(tuple.Tuple)
	if !ok || t.IsNull() || t.Len() > 255 {
		return tuple.Tuple{}, vmerr.Error(vmerr.CodeTypeCheck)
	}
	return t, nil
}

func (s *State) GetGlobal(idx int) (any, error) {
	if idx < 0 || idx >= 255 {
		return nil, vmerr.Error(vmerr.CodeRangeCheck, "tuple index out of range")
	}
	if idx >= s.Reg.C7.Len() {
		return nil, nil
	}
	val, err := s.Reg.C7.Index(idx)
	if err != nil {
		return nil, err
	}
	return bindClonedValueTrace(val, s.Cells.Trace()), nil
}

func (s *State) SetGlobal(idx int, val any) error {
	if idx < 0 || idx >= 255 {
		return vmerr.Error(vmerr.CodeRangeCheck, "tuple index out of range")
	}

	tup := s.Reg.C7.Copy()
	if idx >= tup.Len() && val == nil {
		return nil
	}

	if err := s.ConsumeTupleGasLen(max(tup.Len(), idx+1)); err != nil {
		// C++ releases the active c7 reference before charging for the
		// replacement tuple, so a failed charge leaves a non-null empty c7.
		// SetC7 only rejects a null tuple, which this one never is, and the
		// out-of-gas error must reach the caller regardless.
		_ = s.SetC7(tuple.NewTupleValue())
		return err
	}
	if err := tup.SetExtend(idx, val); err != nil {
		return err
	}
	return s.SetC7(tup)
}

func (s *State) SetGasLimit(limit int64) error {
	if limit < s.Gas.Used() {
		return vmerr.Error(vmerr.CodeOutOfGas)
	}
	s.Gas.ChangeLimit(limit)
	// the stop happens whenever the flag is armed, regardless of whether any
	// gas credit was outstanding
	if s.StopOnAccept {
		return ErrStopOnAccept
	}
	return nil
}

func (s *State) HandleOutOfGas() error {
	s.Stack.Clear()
	return s.Stack.PushSmallInt(s.Gas.Used())
}

func (s *State) TryCommitCurrent() bool {
	if s.Reg.D[0] == nil || s.Reg.D[1] == nil {
		return false
	}
	if s.Reg.D[0].Depth() > s.maxDataDepth || s.Reg.D[1].Depth() > s.maxDataDepth {
		return false
	}
	if s.Reg.D[0].Level() != 0 || s.Reg.D[1].Level() != 0 {
		return false
	}
	s.Committed = CommittedState{
		Data:      s.Reg.D[0],
		Actions:   s.Reg.D[1],
		Committed: true,
	}
	return true
}

func (s *State) ForceCommitCurrent() error {
	if !s.TryCommitCurrent() {
		return vmerr.Error(vmerr.CodeCellOverflow, "cannot commit too deep cells as new data/actions")
	}
	return nil
}

func (s *State) ThrowException(code *big.Int, arg ...any) error {
	s.Stack.Clear()
	if len(arg) == 1 {
		if err := s.Stack.PushAny(arg[0]); err != nil {
			return err
		}
	} else if len(arg) == 0 {
		if err := s.Stack.PushSmallInt(0); err != nil {
			return err
		}
	} else {
		return errors.New("too many arguments")
	}

	if err := s.Stack.PushInt(code); err != nil {
		return err
	}

	s.CurrentCode = cell.BeginCell().ToSlice()
	if err := s.consumeGasChecked(ExceptionGasPrice); err != nil {
		return err
	}

	return s.Jump(s.Reg.C[2])
}

func (c ControlData) Copy() ControlData {
	return ControlData{
		Save:    c.Save.Copy(),
		Stack:   c.Stack,
		NumArgs: c.NumArgs,
		CP:      c.CP,
	}
}

func ForceControlData(cont Continuation) Continuation {
	if cont.GetControlData() == nil {
		cont = &ArgExtContinuation{
			Data: ControlData{
				NumArgs: ControlDataAllArgs,
				CP:      CP,
			},
			Ext: cont,
		}
		return cont
	}
	// Continuations are shared by registers, stacks and save areas, so the
	// caller gets its own top level before it edits the control data.
	return cont.Copy()
}
