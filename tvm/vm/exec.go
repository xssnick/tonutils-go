package vm

import (
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

const (
	continuationActionCall = "calling"
	continuationActionJump = "jumping"
)

type continuationStackPlan struct {
	data *ControlData
	cp   int
	skip int
}

func (s *State) Return(args ...int) error {
	if len(args) == 0 && !s.TraceEnabled() {
		// A simple return has one jump, no stack adjustment, and restores
		// only c0. The return frame itself may be shared: never modify it.
		if c, ok := s.Reg.C[0].(*OrdinaryContinuation); ok && c != nil && c.Data.Stack == nil && c.Data.NumArgs < 0 {
			saved := &c.Data.Save
			if saved.C[1] == nil && saved.C[2] == nil && saved.C[3] == nil && saved.D[0] == nil && saved.D[1] == nil && saved.C7.IsNull() {
				s.Reg.C[0] = saved.C[0]
				if IsNullContinuation(s.Reg.C[0]) {
					s.Reg.C[0] = quitContinuation(0)
				}
				s.adoptCurrentCode(c.Code)
				return forceContinuationCodepage(s, c.Data.CP)
			}
		}
	}
	return s.returnTo(0, 0, args...)
}

func (s *State) ReturnAlt(args ...int) error {
	return s.returnTo(1, 1, args...)
}

func (s *State) returnTo(regIdx int, exitCode int64, args ...int) error {
	cont := Continuation(quitContinuation(exitCode))
	s.Reg.C[regIdx], cont = cont, s.Reg.C[regIdx]
	if len(args) == 1 {
		return s.JumpArgs(cont, args[0])
	} else if len(args) == 0 {
		return s.Jump(cont)
	}
	return fmt.Errorf("only one arg supported")
}

func planContinuationStack(current *Stack, data *ControlData, passArgs int, action string) (continuationStackPlan, error) {
	plan := continuationStackPlan{
		data: data,
		cp:   -1,
	}

	depth := current.Len()
	if data != nil {
		if passArgs > depth || data.NumArgs > depth {
			return plan, vmerr.Error(vmerr.CodeStackUnderflow, "stack underflow while "+action+" a continuation: not enough arguments on stack")
		}
		if data.NumArgs > passArgs && passArgs >= 0 {
			return plan, vmerr.Error(vmerr.CodeStackUnderflow, "stack underflow while "+action+" a closure continuation: not enough arguments passed")
		}

		plan.cp = data.NumArgs
		if passArgs >= 0 {
			if plan.cp >= 0 {
				plan.skip = passArgs - plan.cp
			} else {
				plan.cp = passArgs
			}
		}
		return plan, nil
	}

	if passArgs > depth {
		return plan, vmerr.Error(vmerr.CodeStackUnderflow, "stack underflow while "+action+" a continuation: not enough arguments on stack")
	}
	if passArgs >= 0 {
		plan.cp = passArgs
	}
	return plan, nil
}

func (p continuationStackPlan) hasCapturedStack() bool {
	return p.data != nil && p.data.Stack != nil && p.data.Stack.Len() > 0
}

// planContinuationStack has already checked the available arguments and the
// continuation's arity. Charge the resulting depth before copying any captured
// values or moving arguments out of the caller's stack.
func (p continuationStackPlan) extendCapturedStack(s *State) (*Stack, error) {
	copyCount := p.cp
	if copyCount < 0 {
		copyCount = s.Stack.Len()
	}
	if err := s.ConsumeStackGasLen(p.data.Stack.Len() + copyCount); err != nil {
		return nil, err
	}

	next := p.data.Stack.Copy()
	next.SetTrace(cell.CombineTraces(next.trace, s.Cells.Trace()))
	if copyCount > 0 {
		if err := next.MoveFrom(s.Stack, copyCount); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func (p continuationStackPlan) buildCallStack(s *State) (*Stack, error) {
	if p.hasCapturedStack() {
		next, err := p.extendCapturedStack(s)
		if err != nil {
			return nil, err
		}
		if p.skip > 0 {
			if err = s.Stack.Drop(p.skip); err != nil {
				return nil, err
			}
		}
		return next, nil
	}

	if p.cp >= 0 {
		if err := s.ConsumeStackGasLen(p.cp); err != nil {
			return nil, err
		}
		return s.Stack.SplitTop(p.cp, p.skip)
	}
	// Passing the whole stack transfers ownership without a depth charge.
	next := s.Stack
	s.Stack = nil
	return next, nil
}

func (p continuationStackPlan) applyJumpStack(s *State) error {
	if p.hasCapturedStack() {
		next, err := p.extendCapturedStack(s)
		if err != nil {
			return err
		}
		s.Stack = next
		return nil
	}

	if p.cp >= 0 && p.cp < s.Stack.Len() {
		if err := s.ConsumeStackGasLen(p.cp); err != nil {
			return err
		}
		return s.Stack.DropAfter(p.cp)
	}
	return nil
}

func (s *State) Call(c Continuation) error {
	data := c.GetControlData()
	if data != nil {
		if !IsNullContinuation(data.Save.C[0]) {
			return s.Jump(c)
		}
		if data.Stack != nil || data.NumArgs >= 0 {
			// if cont has non-empty stack or expects fixed number of arguments, call is not simple
			return s.CallArgs(c, -1, -1)
		}
	}

	// An arbitrary continuation can inspect or keep the current cursor.
	// Let it see the same saved window as the caller.
	s.currentCodeOwned = false
	s.saveReturn()
	return s.JumpTo(c)
}

// CallCode calls an ordinary code window that takes all stack arguments
// and restores no control registers. It never retains the supplied window.
func (s *State) CallCode(code *cell.Slice) error {
	s.saveReturn()
	return s.JumpToCode(code, s.CP)
}

// NewCodeContinuation snapshots a code window with no saved registers
// and no argument limit. The caller may immediately reuse its cursor.
func NewCodeContinuation(code *cell.Slice, cp int) *OrdinaryContinuation {
	frame := new(struct {
		cont   OrdinaryContinuation
		window cell.Slice
	})
	frame.window = *code
	frame.cont.Code = &frame.window
	frame.cont.Data.NumArgs = ControlDataAllArgs
	frame.cont.Data.CP = cp
	return &frame.cont
}

func (s *State) saveReturn() {
	var ret *OrdinaryContinuation
	if s.currentCodeOwned {
		// Keep the return position in the frame and reuse the State's
		// private cursor for the callee. A re-entered frame always sees
		// the original position, even after nested calls.
		ret = NewCodeContinuation(s.CurrentCode, s.CP)
	} else {
		ret = &OrdinaryContinuation{Code: s.CurrentCode}
		ret.Data.NumArgs = ControlDataAllArgs
		ret.Data.CP = s.CP
	}
	ret.Data.Save.C[0] = shareContinuation(s.Reg.C[0])
	s.Reg.C[0] = ret
}

func (s *State) CallArgs(c Continuation, passArgs, retArgs int) error {
	data := c.GetControlData()
	if data != nil {
		if !IsNullContinuation(data.Save.C[0]) {
			// call reduces to a jump
			return s.JumpArgs(c, passArgs)
		}
	}

	plan, err := planContinuationStack(s.Stack, data, passArgs, continuationActionCall)
	if err != nil {
		return err
	}

	oldC0 := s.Reg.C[0]
	newStack, err := plan.buildCallStack(s)
	if err != nil {
		if data != nil {
			// C++ moves c0 out and preclears target save slots before the
			// stack-gas charge. Apply that observable state only on failure;
			// the successful target jump overwrites all precleared slots.
			s.Reg.C[0] = nil
			s.Reg.preclearWith(&data.Save)
		}
		return err
	}

	ret := &OrdinaryContinuation{
		Data: ControlData{
			Stack:   s.Stack,
			NumArgs: retArgs,
			CP:      s.CP,
		},
		Code: s.CurrentCode,
	}
	ret.Data.Save.C[0] = shareContinuation(oldC0)
	// ret captured the CurrentCode pointer, the next jump must not overwrite it
	s.currentCodeOwned = false

	s.Stack = newStack
	s.Reg.C[0] = ret
	return s.JumpTo(c)
}

func (s *State) Jump(c Continuation) error {
	data := c.GetControlData()
	if data != nil && (data.Stack != nil || data.NumArgs >= 0) {
		return s.JumpArgs(c, -1)
	}
	return s.JumpTo(c)
}

// JumpToCode performs the common ordinary-continuation jump when there is no
// control-data adjustment. It lets implicit/ref opcodes keep the parsed code
// window in caller-owned scratch instead of allocating a one-shot
// OrdinaryContinuation and Slice.
func (s *State) JumpToCode(code *cell.Slice, cp int) error {
	s.TraceStack("[JUMP]", s.Stack)
	s.adoptCurrentCode(code)
	return applyContinuationCodepage(s, cp)
}

func (s *State) JumpArgs(c Continuation, passArgs int) error {
	c, err := s.adjustJumpCont(c, passArgs)
	if err != nil {
		return err
	}
	return s.JumpTo(c)
}

func (s *State) JumpTo(c Continuation) (err error) {
	s.TraceStack("[JUMP]", s.Stack)

	var iter int
	for c != nil {
		var jumpErr error
		c, jumpErr = c.Jump(s)
		if jumpErr != nil && !IsHandledException(jumpErr) {
			return jumpErr
		}
		// A quit signal is a regular jump return: the terminating iteration
		// is still counted and charged, and running out of gas on that charge
		// overrides the exit code.
		iter++

		if s.GlobalVersion >= 9 && iter > FreeNestedContJump {
			if err = s.ConsumeGas(1); err != nil {
				return err
			}
		}
		if jumpErr != nil {
			return jumpErr
		}

		if c != nil && s.GlobalVersion >= 9 {
			if data := c.GetControlData(); data != nil && (data.Stack != nil || data.NumArgs >= 0) {
				// if cont has non-empty stack or expects fixed number of arguments, jump is not simple
				c, err = s.adjustJumpCont(c, -1)
				if err != nil {
					return err
				}
			}
		}
	}

	return
}

func (s *State) adjustJumpCont(c Continuation, passArgs int) (Continuation, error) {
	if s.TraceEnabled() {
		s.Tracef("ADJUST JUMP CONT: %d", passArgs)
	}

	plan, err := planContinuationStack(s.Stack, c.GetControlData(), passArgs, continuationActionJump)
	if err != nil {
		return nil, err
	}

	if err = plan.applyJumpStack(s); err != nil {
		if plan.data != nil {
			s.Reg.preclearWith(&plan.data.Save)
		}
		return nil, err
	}

	return c, nil
}

func (s *State) ExtractCurrentContinuation(saveCR, stackCopy, ccArgs int) (*OrdinaryContinuation, error) {
	var newStack *Stack
	var capturedStack *Stack
	if stackCopy < 0 || stackCopy == s.Stack.Len() {
		// the whole stack moves along as the current stack; cc captures nothing
		newStack = s.Stack
	} else if stackCopy > 0 {
		if stackCopy > s.Stack.Len() {
			return nil, errStackUnderflow
		}
		if err := s.ConsumeStackGasLen(stackCopy); err != nil {
			return nil, err
		}
		ns, err := s.Stack.SplitTop(stackCopy, 0)
		if err != nil {
			return nil, err
		}
		newStack = ns
		capturedStack = s.Stack
	} else {
		newStack = NewStack()
		newStack.trace = s.Stack.trace
		capturedStack = s.Stack
	}

	cc := &OrdinaryContinuation{
		Data: ControlData{
			NumArgs: ccArgs,
			CP:      s.CP,
			Stack:   capturedStack,
		},
		Code: s.CurrentCode,
	}
	// cc captured the CurrentCode pointer, the next jump must not overwrite it
	s.currentCodeOwned = false
	s.Stack = newStack

	if saveCR&7 != 0 {
		cData := cc.GetControlData()
		if saveCR&1 != 0 {
			cData.Save.C[0] = shareContinuation(s.Reg.C[0])
			s.Reg.C[0] = quitCont0
		}
		if saveCR&2 != 0 {
			cData.Save.C[1] = shareContinuation(s.Reg.C[1])
			s.Reg.C[1] = quitCont1
		}
		if saveCR&4 != 0 {
			cData.Save.C[2] = shareContinuation(s.Reg.C[2])
			s.Reg.C[2] = nil
		}
	}
	return cc, nil
}

// shareContinuation is used when the current control registers are captured
// into a continuation's Save area. Continuations are shared here instead of
// deep-copied: every mutation site in the codebase clones the continuation
// first (cloneContinuation / control-register reads go through
// cloneControlRegisterValue, stack pushes go through shareStackValue), so a
// continuation reachable from a register or a Save slot is never mutated in
// place. Deep-copying here used to duplicate the whole return chain on every
// call.
func shareContinuation(cont Continuation) Continuation {
	return cont
}
