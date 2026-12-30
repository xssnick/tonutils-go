package funcs

import (
	"math/big"
	mathbits "math/bits"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	vm.List = append(vm.List,
		func() vm.OP { return CDATASIZEQ() },
		func() vm.OP { return CDATASIZE() },
		func() vm.OP { return SDATASIZEQ() },
		func() vm.OP { return SDATASIZE() },
		func() vm.OP { return LDVARINT16() },
		func() vm.OP { return STVARINT16() },
		func() vm.OP { return LDVARUINT32() },
		func() vm.OP { return LDVARINT32() },
		func() vm.OP { return STVARUINT32() },
		func() vm.OP { return STVARINT32() },
		func() vm.OP { return LDMSGADDR() },
		func() vm.OP { return LDMSGADDRQ() },
		func() vm.OP { return PARSEMSGADDR() },
		func() vm.OP { return PARSEMSGADDRQ() },
		func() vm.OP { return REWRITESTDADDR() },
		func() vm.OP { return REWRITESTDADDRQ() },
		func() vm.OP { return REWRITEVARADDR() },
		func() vm.OP { return REWRITEVARADDRQ() },
		func() vm.OP { return LDSTDADDR() },
		func() vm.OP { return LDSTDADDRQ() },
		func() vm.OP { return LDOPTSTDADDR() },
		func() vm.OP { return LDOPTSTDADDRQ() },
		func() vm.OP { return STSTDADDR() },
		func() vm.OP { return STSTDADDRQ() },
		func() vm.OP { return STOPTSTDADDR() },
		func() vm.OP { return STOPTSTDADDRQ() },
		func() vm.OP { return RAWRESERVE() },
		func() vm.OP { return RAWRESERVEX() },
		func() vm.OP { return SETCODE() },
		func() vm.OP { return SETLIBCODE() },
		func() vm.OP { return CHANGELIB() },
		func() vm.OP { return SENDMSG() },
	)
}

type storageStat struct {
	limit           uint64
	cells           uint64
	bits            uint64
	refs            uint64
	seen            map[cell.Hash]struct{}
	state           *vm.State
	deferLoadGasErr bool
	loadGasErr      error
}

func newStorageStat(limit uint64, state *vm.State) *storageStat {
	return &storageStat{
		limit: limit,
		seen:  map[cell.Hash]struct{}{},
		state: state,
	}
}

func (s *storageStat) addCell(cl *cell.Cell) (bool, error) {
	if cl == nil {
		return true, nil
	}
	return s.addCellWithTrace(cl, cl.Trace())
}

func (s *storageStat) addCellWithTrace(cl *cell.Cell, trace *cell.Trace) (bool, error) {
	if cl == nil {
		return true, nil
	}
	key := cl.HashKey()
	if _, ok := s.seen[key]; ok {
		return true, nil
	}
	if s.cells >= s.limit {
		return false, nil
	}
	if s.state != nil {
		// A load observer cannot record a lazy placeholder, it has no body.
		var err error
		if cl, err = cl.Prewarm(); err != nil {
			return false, err
		}

		// The cell itself is registered, not just its key: the keyed form marks
		// the cell loaded without reporting it, which both hides this walk from a
		// first-load observer and makes every later genuine load of the same cell
		// look like a repeat, silencing the observer for the whole subtree. Gas is
		// unaffected — both forms charge the same first-load and repeat prices.
		if err := s.state.Cells.RegisterCellLoad(cl); err != nil {
			if !s.deferLoadGasErr {
				return false, err
			}
			code, ok := vmerr.ErrorCode(err)
			if !ok || code != vmerr.CodeOutOfGas {
				return false, err
			}
			if s.loadGasErr == nil {
				s.loadGasErr = err
			}
		}
	}
	s.seen[key] = struct{}{}
	s.cells++

	var sl cell.Slice
	if s.state != nil {
		// the storage-stat walk allows special cells and counts them as raw
		// data, but a virtualized pruned branch still aborts the VM
		if err := s.state.Cells.BeginParseSpecialNoCreateIntoWithTrace(cl, trace, &sl); err != nil {
			return false, err
		}
	} else {
		if err := cl.BeginParseIntoWithTrace(&sl, trace); err != nil {
			return false, err
		}
	}
	s.bits += uint64(sl.BitsLeft())
	s.refs += uint64(sl.RefsNum())
	for i := 0; i < sl.RefsNum(); i++ {
		ref, refTrace, err := sl.PeekRefCellAtWithTrace(i)
		if err != nil {
			return false, err
		}
		ok, err := s.addCellWithTrace(ref, refTrace)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

func (s *storageStat) addSlice(sl *cell.Slice) (bool, error) {
	if sl == nil {
		return true, nil
	}
	s.bits += uint64(sl.BitsLeft())
	s.refs += uint64(sl.RefsNum())
	for i := 0; i < sl.RefsNum(); i++ {
		ref, refTrace, err := sl.PeekRefCellAtWithTrace(i)
		if err != nil {
			return false, err
		}
		ok, err := s.addCellWithTrace(ref, refTrace)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

func dataSizeOp(name string, prefix helpers.BitPrefix, mode int) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			bound, err := state.Stack.PopInt()
			if err != nil {
				return err
			}

			var cellArg *cell.Cell
			var sliceArg *cell.Slice
			if mode&2 != 0 {
				sl, popErr := state.Stack.PopSlice()
				if popErr != nil {
					return popErr
				}
				sliceArg = sl
			} else {
				cl, popErr := state.Stack.PopMaybeCell()
				if popErr != nil {
					return popErr
				}
				cellArg = cl
			}

			if bound == nil || bound.Sign() < 0 {
				return vmerr.Error(vmerr.CodeRangeCheck, "finite non-negative integer expected")
			}
			limit := uint64((1 << 63) - 1)
			if bound.BitLen() <= 63 {
				limit = bound.Uint64()
			}

			stat := newStorageStat(limit, state)
			stat.deferLoadGasErr = state.GlobalVersion <= 3
			var ok bool
			if mode&2 != 0 {
				ok, err = stat.addSlice(sliceArg)
			} else {
				ok, err = stat.addCell(cellArg)
			}
			if err != nil {
				return err
			}

			if !ok && mode&1 == 0 {
				return vmerr.Error(vmerr.CodeCellOverflow, "scanned too many cells")
			}
			if stat.loadGasErr != nil {
				return stat.loadGasErr
			}
			if ok {
				if err = pushSmallInt(state, int64(stat.cells)); err != nil {
					return err
				}
				if err = pushSmallInt(state, int64(stat.bits)); err != nil {
					return err
				}
				if err = pushSmallInt(state, int64(stat.refs)); err != nil {
					return err
				}
			}
			if mode&1 != 0 {
				return state.Stack.PushBool(ok)
			}
			return nil
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func CDATASIZEQ() *helpers.SimpleOP {
	return dataSizeOp("CDATASIZEQ", helpers.BytesPrefix(0xF9, 0x40), 1)
}
func CDATASIZE() *helpers.SimpleOP {
	return dataSizeOp("CDATASIZE", helpers.BytesPrefix(0xF9, 0x41), 0)
}
func SDATASIZEQ() *helpers.SimpleOP {
	return dataSizeOp("SDATASIZEQ", helpers.BytesPrefix(0xF9, 0x42), 3)
}
func SDATASIZE() *helpers.SimpleOP {
	return dataSizeOp("SDATASIZE", helpers.BytesPrefix(0xF9, 0x43), 2)
}

func loadVarIntegerFromSlice(src *cell.Slice, lenBits uint, signed bool) (*big.Int, *cell.Slice, bool) {
	work := src.Copy()
	ln, err := work.LoadUInt(lenBits)
	if err != nil {
		return nil, src, false
	}
	var val *big.Int
	if signed {
		val, err = work.LoadBigInt(uint(ln) * 8)
		if err != nil {
			return nil, src, false
		}
	} else {
		val, err = work.LoadBigUInt(uint(ln) * 8)
		if err != nil {
			return nil, src, false
		}
	}
	return val, work, true
}

func storeVarInteger(dst *cell.Builder, x *big.Int, lenBits uint, signed, quiet bool) (bool, error) {
	if x == nil {
		return false, vmerr.Error(vmerr.CodeRangeCheck)
	}
	maxLen := 1 << lenBits
	var ln int
	if !signed {
		if x.Sign() < 0 {
			return false, vmerr.Error(vmerr.CodeRangeCheck)
		}
		ln = (x.BitLen() + 7) >> 3
	} else if x.Sign() != 0 {
		bitLen := x.BitLen() + 1
		if x.Sign() < 0 {
			absMinusOne := new(big.Int).Neg(x)
			absMinusOne.Sub(absMinusOne, funcsBigIntOne)
			bitLen = absMinusOne.BitLen() + 1
		}
		ln = (bitLen + 7) >> 3
	}
	if ln >= maxLen {
		return false, vmerr.Error(vmerr.CodeRangeCheck)
	}
	if !dst.CanExtendBy(lenBits+uint(ln*8), 0) {
		if quiet {
			return false, nil
		}
		return false, vmerr.Error(vmerr.CodeCellOverflow, "cannot serialize a variable-length integer")
	}
	if err := dst.StoreUInt(uint64(ln), lenBits); err != nil {
		return false, err
	}
	if signed {
		if err := dst.StoreBigInt(x, uint(ln*8)); err != nil {
			return false, err
		}
	} else {
		if err := dst.StoreBigUInt(x, uint(ln*8)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func loadVarIntOp(name string, prefix helpers.BitPrefix, lenBits uint, signed bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			src, err := state.Stack.PopSlice()
			if err != nil {
				return err
			}
			val, rest, ok := loadVarIntegerFromSlice(src, lenBits, signed)
			if !ok {
				return vmerr.Error(vmerr.CodeCellUnderflow, "cannot deserialize a variable-length integer")
			}
			if err = state.Stack.PushOwnedInt(val); err != nil {
				return err
			}
			return state.Stack.PushOwnedSlice(rest)
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func storeVarIntOp(name string, prefix helpers.BitPrefix, lenBits uint, signed bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if err := checkStackDepth(state, 2); err != nil {
				return err
			}

			x, err := state.Stack.PopIntRead()
			if err != nil {
				return err
			}
			dst, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			ok, err := storeVarInteger(dst, x, lenBits, signed, false)
			if err != nil {
				return err
			}
			if !ok {
				return vmerr.Error(vmerr.CodeCellOverflow)
			}
			return state.Stack.PushOwnedBuilder(dst)
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func LDVARINT16() *helpers.SimpleOP {
	return loadVarIntOp("LDVARINT16", helpers.BytesPrefix(0xFA, 0x01), 4, true)
}
func STVARINT16() *helpers.SimpleOP {
	return storeVarIntOp("STVARINT16", helpers.BytesPrefix(0xFA, 0x03), 4, true)
}
func LDVARUINT32() *helpers.SimpleOP {
	return loadVarIntOp("LDVARUINT32", helpers.BytesPrefix(0xFA, 0x04), 5, false)
}
func LDVARINT32() *helpers.SimpleOP {
	return loadVarIntOp("LDVARINT32", helpers.BytesPrefix(0xFA, 0x05), 5, true)
}
func STVARUINT32() *helpers.SimpleOP {
	return storeVarIntOp("STVARUINT32", helpers.BytesPrefix(0xFA, 0x06), 5, false)
}
func STVARINT32() *helpers.SimpleOP {
	return storeVarIntOp("STVARINT32", helpers.BytesPrefix(0xFA, 0x07), 5, true)
}

type parsedMsgAddress struct {
	Kind      int
	Anycast   *cell.Slice
	Workchain int32
	Addr      *cell.Slice
}

func loadSliceBits(sl *cell.Slice, bits uint) (*cell.Slice, error) {
	return sl.FetchSubslice(bits, 0)
}

func parseMaybeAnycast(sl *cell.Slice, globalVersion int) (*cell.Slice, bool) {
	has, err := sl.LoadBoolBit()
	if err != nil {
		return nil, false
	}
	if !has {
		return nil, true
	}
	if globalVersion >= 10 {
		return nil, false
	}
	depth, err := sl.LoadUInt(5)
	if err != nil || depth < 1 || depth > 30 {
		return nil, false
	}
	pfx, err := loadSliceBits(sl, uint(depth))
	if err != nil {
		return nil, false
	}
	return pfx, true
}

func parseMessageAddress(src *cell.Slice, globalVersion int) (*parsedMsgAddress, *cell.Slice, bool) {
	work := src.Copy()
	typ, err := work.LoadUInt(2)
	if err != nil {
		return nil, src, false
	}
	switch typ {
	case 0:
		return &parsedMsgAddress{Kind: 0}, work, true
	case 1:
		ln, err := work.LoadUInt(9)
		if err != nil {
			return nil, src, false
		}
		addrBits, err := loadSliceBits(work, uint(ln))
		if err != nil {
			return nil, src, false
		}
		return &parsedMsgAddress{Kind: 1, Addr: addrBits}, work, true
	case 2:
		pfx, ok := parseMaybeAnycast(work, globalVersion)
		if !ok {
			return nil, src, false
		}
		wc, err := work.LoadInt(8)
		if err != nil {
			return nil, src, false
		}
		addrBits, err := loadSliceBits(work, 256)
		if err != nil {
			return nil, src, false
		}
		return &parsedMsgAddress{Kind: 2, Anycast: pfx, Workchain: int32(wc), Addr: addrBits}, work, true
	case 3:
		if globalVersion >= 10 {
			return nil, src, false
		}
		pfx, ok := parseMaybeAnycast(work, globalVersion)
		if !ok {
			return nil, src, false
		}
		ln, err := work.LoadUInt(9)
		if err != nil {
			return nil, src, false
		}
		wc, err := work.LoadInt(32)
		if err != nil {
			return nil, src, false
		}
		addrBits, err := loadSliceBits(work, uint(ln))
		if err != nil {
			return nil, src, false
		}
		return &parsedMsgAddress{Kind: 3, Anycast: pfx, Workchain: int32(wc), Addr: addrBits}, work, true
	default:
		return nil, src, false
	}
}

func consumedPrefixSlice(src, rest *cell.Slice) (*cell.Slice, error) {
	consumedBits := src.BitsLeft() - rest.BitsLeft()
	consumedRefs := src.RefsNum() - rest.RefsNum()
	return src.Subslice(0, 0, consumedBits, consumedRefs)
}

func pushParsedMessageTuple(state *vm.State, addr *parsedMsgAddress) error {
	var tup tuple.Tuple
	switch addr.Kind {
	case 0:
		tup = tuple.NewTupleValue(big.NewInt(0))
	case 1:
		tup = tuple.NewTupleValue(big.NewInt(1), addr.Addr)
	case 2, 3:
		var anycast any
		if addr.Anycast != nil {
			anycast = addr.Anycast
		}
		tup = tuple.NewTupleValue(
			big.NewInt(int64(addr.Kind)),
			anycast,
			big.NewInt(int64(addr.Workchain)),
			addr.Addr,
		)
	default:
		return vmerr.Error(vmerr.CodeCellUnderflow, "cannot parse a MsgAddress")
	}
	return state.Stack.PushTuple(tup)
}

func rewriteAddrBits(addrBits, prefix *cell.Slice) (*cell.Slice, bool) {
	if prefix == nil || prefix.BitsLeft() == 0 {
		return addrBits.Copy(), true
	}
	if prefix.BitsLeft() > addrBits.BitsLeft() {
		return nil, false
	}
	if prefix.BitsLeft() == addrBits.BitsLeft() {
		return prefix.Copy(), true
	}
	b := cell.BeginCell()
	pfxBytes, err := prefix.PreloadSlice(prefix.BitsLeft())
	if err != nil {
		return nil, false
	}
	if err = b.StoreSlice(pfxBytes, uint(prefix.BitsLeft())); err != nil {
		return nil, false
	}
	rest := addrBits.Copy()
	if !rest.SkipFirst(uint(prefix.BitsLeft()), 0) {
		return nil, false
	}
	restBytes, err := rest.PreloadSlice(rest.BitsLeft())
	if err != nil {
		return nil, false
	}
	if err = b.StoreSlice(restBytes, uint(rest.BitsLeft())); err != nil {
		return nil, false
	}
	return b.ToSlice(), true
}

func loadMessageAddrOp(name string, prefix helpers.BitPrefix, stdOnly, quiet, optStd bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			src, err := state.Stack.PopSlice()
			if err != nil {
				return err
			}
			if optStd {
				if src.BitsLeft() < 2 {
					if quiet {
						if err = state.Stack.PushOwnedSlice(src); err != nil {
							return err
						}
						return state.Stack.PushBool(false)
					}
					return vmerr.Error(vmerr.CodeCellUnderflow)
				}
				if tag, _ := src.PreloadUInt(2); tag == 0 {
					rest := src.Copy()
					if err = rest.SkipBits(2); err != nil {
						return err
					}
					if err = state.Stack.PushAny(nil); err != nil {
						return err
					}
					if err = state.Stack.PushOwnedSlice(rest); err != nil {
						return err
					}
					if quiet {
						return state.Stack.PushBool(true)
					}
					return nil
				}
			}
			var rest *cell.Slice
			ok := true
			// addr_std$10 without anycast has a fixed 8 + 256 bit payload.
			// LD*ADDR returns the original slice prefix, not its decoded fields.
			if src.BitsLeft() >= 267 && src.PreloadUInt16Padded()>>13 == 4 {
				rest = src.Copy()
				_ = rest.SkipBits(267)
			} else {
				var addr *parsedMsgAddress
				addr, rest, ok = parseMessageAddress(src, state.GlobalVersion)
				ok = ok && (!stdOnly || addr.Kind == 2)
			}
			if !ok {
				if quiet {
					if err = state.Stack.PushOwnedSlice(src); err != nil {
						return err
					}
					return state.Stack.PushBool(false)
				}
				msg := "cannot load a MsgAddress"
				if stdOnly {
					msg = "cannot load a MsgAddressInt"
				}
				return vmerr.Error(vmerr.CodeCellUnderflow, msg)
			}
			addrSlice, err := consumedPrefixSlice(src, rest)
			if err != nil {
				return err
			}
			if err = state.Stack.PushOwnedSlice(addrSlice); err != nil {
				return err
			}
			if err = state.Stack.PushOwnedSlice(rest); err != nil {
				return err
			}
			if quiet {
				return state.Stack.PushBool(true)
			}
			return nil
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func stdAddrV12(op *helpers.SimpleOP) *helpers.SimpleOP {
	op.MinVersion = 12
	return op
}

func LDMSGADDR() *helpers.SimpleOP {
	return loadMessageAddrOp("LDMSGADDR", helpers.BytesPrefix(0xFA, 0x40), false, false, false)
}
func LDMSGADDRQ() *helpers.SimpleOP {
	return loadMessageAddrOp("LDMSGADDRQ", helpers.BytesPrefix(0xFA, 0x41), false, true, false)
}
func LDSTDADDR() *helpers.SimpleOP {
	return stdAddrV12(loadMessageAddrOp("LDSTDADDR", helpers.BytesPrefix(0xFA, 0x48), true, false, false))
}
func LDSTDADDRQ() *helpers.SimpleOP {
	return stdAddrV12(loadMessageAddrOp("LDSTDADDRQ", helpers.BytesPrefix(0xFA, 0x49), true, true, false))
}
func LDOPTSTDADDR() *helpers.SimpleOP {
	return stdAddrV12(loadMessageAddrOp("LDOPTSTDADDR", helpers.BytesPrefix(0xFA, 0x50), true, false, true))
}
func LDOPTSTDADDRQ() *helpers.SimpleOP {
	return stdAddrV12(loadMessageAddrOp("LDOPTSTDADDRQ", helpers.BytesPrefix(0xFA, 0x51), true, true, true))
}

func parseMsgAddrOp(name string, prefix helpers.BitPrefix, quiet bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			src, err := state.Stack.PopSlice()
			if err != nil {
				return err
			}
			addr, rest, ok := parseMessageAddress(src, state.GlobalVersion)
			if !ok || rest.BitsLeft() != 0 || rest.RefsNum() != 0 {
				if quiet {
					return state.Stack.PushBool(false)
				}
				return vmerr.Error(vmerr.CodeCellUnderflow, "cannot parse a MsgAddress")
			}
			if err = pushParsedMessageTuple(state, addr); err != nil {
				return err
			}
			if quiet {
				return state.Stack.PushBool(true)
			}
			return nil
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func PARSEMSGADDR() *helpers.SimpleOP {
	return parseMsgAddrOp("PARSEMSGADDR", helpers.BytesPrefix(0xFA, 0x42), false)
}
func PARSEMSGADDRQ() *helpers.SimpleOP {
	return parseMsgAddrOp("PARSEMSGADDRQ", helpers.BytesPrefix(0xFA, 0x43), true)
}

func rewriteMsgAddrOp(name string, prefix helpers.BitPrefix, allowVar, quiet bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			src, err := state.Stack.PopSlice()
			if err != nil {
				return err
			}
			addr, rest, ok := parseMessageAddress(src, state.GlobalVersion)
			if !ok || rest.BitsLeft() != 0 || rest.RefsNum() != 0 {
				if quiet {
					return state.Stack.PushBool(false)
				}
				return vmerr.Error(vmerr.CodeCellUnderflow, "cannot parse a MsgAddress")
			}
			if addr.Kind != 2 && addr.Kind != 3 {
				if quiet {
					return state.Stack.PushBool(false)
				}
				return vmerr.Error(vmerr.CodeCellUnderflow, "cannot parse a MsgAddressInt")
			}
			rewritten, ok := rewriteAddrBits(addr.Addr, addr.Anycast)
			if !ok {
				if quiet {
					return state.Stack.PushBool(false)
				}
				return vmerr.Error(vmerr.CodeCellUnderflow, "cannot rewrite address in a MsgAddressInt")
			}
			if allowVar && addr.Anycast != nil && addr.Anycast.BitsLeft() > 0 && addr.Anycast.BitsLeft() < addr.Addr.BitsLeft() {
				// the rewritten address is finalized into a cell and loaded
				// back: the load is deduplicated by hash, so a repeated
				// rewrite of the same address costs the reload price and the
				// hash cheapens later loads of an identical cell
				rewrittenBits, err := rewritten.PreloadSlice(rewritten.BitsLeft())
				if err != nil {
					return err
				}
				builder := cell.BeginCell()
				if err = builder.StoreSlice(rewrittenBits, rewritten.BitsLeft()); err != nil {
					return err
				}
				rewrittenCell, err := builder.EndCellSpecial(false)
				if err != nil {
					return err
				}
				if err = state.Cells.RegisterCellCreate(); err != nil {
					return err
				}
				if err = state.Cells.RegisterCellLoad(rewrittenCell); err != nil {
					return err
				}
			}
			if !allowVar {
				if rewritten.BitsLeft() != 256 {
					if quiet {
						return state.Stack.PushBool(false)
					}
					return vmerr.Error(vmerr.CodeCellUnderflow, "MsgAddressInt is not a standard 256-bit address")
				}
				data, err := rewritten.PreloadSlice(rewritten.BitsLeft())
				if err != nil {
					return err
				}
				if err = state.Stack.PushSmallInt(int64(addr.Workchain)); err != nil {
					return err
				}
				if err = state.Stack.PushOwnedInt(new(big.Int).SetBytes(data)); err != nil {
					return err
				}
			} else {
				if err = state.Stack.PushSmallInt(int64(addr.Workchain)); err != nil {
					return err
				}
				if err = state.Stack.PushOwnedSlice(rewritten); err != nil {
					return err
				}
			}
			if quiet {
				return state.Stack.PushBool(true)
			}
			return nil
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func REWRITESTDADDR() *helpers.SimpleOP {
	return rewriteMsgAddrOp("REWRITESTDADDR", helpers.BytesPrefix(0xFA, 0x44), false, false)
}
func REWRITESTDADDRQ() *helpers.SimpleOP {
	return rewriteMsgAddrOp("REWRITESTDADDRQ", helpers.BytesPrefix(0xFA, 0x45), false, true)
}
func REWRITEVARADDR() *helpers.SimpleOP {
	return rewriteMsgAddrOp("REWRITEVARADDR", helpers.BytesPrefix(0xFA, 0x46), true, false)
}
func REWRITEVARADDRQ() *helpers.SimpleOP {
	return rewriteMsgAddrOp("REWRITEVARADDRQ", helpers.BytesPrefix(0xFA, 0x47), true, true)
}

func isValidStdMsgAddr(sl *cell.Slice, globalVersion int) bool {
	if sl.BitsLeft() == 267 {
		return sl.RefsNum() == 0 && sl.PreloadUInt16Padded()>>13 == 4
	}
	addr, rest, ok := parseMessageAddress(sl, globalVersion)
	return ok && addr.Kind == 2 && rest.BitsLeft() == 0 && rest.RefsNum() == 0 && addr.Addr.BitsLeft() == 256
}

func storeStdAddrOp(name string, prefix helpers.BitPrefix, quiet bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if err := checkStackDepth(state, 2); err != nil {
				return err
			}

			builder, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			addrSlice, err := state.Stack.PopSlice()
			if err != nil {
				return err
			}
			isStd := isValidStdMsgAddr(addrSlice, state.GlobalVersion)
			if !builder.CanExtendBy(uint(addrSlice.BitsLeft()), uint(addrSlice.RefsNum())) || !isStd {
				if !quiet {
					if !isStd {
						return vmerr.Error(vmerr.CodeCellOverflow, "not a MsgAddressInt")
					}
					return vmerr.Error(vmerr.CodeCellOverflow)
				}
				if err = state.Stack.PushOwnedSlice(addrSlice); err != nil {
					return err
				}
				if err = state.Stack.PushOwnedBuilder(builder); err != nil {
					return err
				}
				return state.Stack.PushBool(true)
			}
			if err = builder.StoreSliceFrom(addrSlice); err != nil {
				return err
			}
			if quiet {
				if err = state.Stack.PushOwnedBuilder(builder); err != nil {
					return err
				}
				return state.Stack.PushBool(false)
			}
			return state.Stack.PushOwnedBuilder(builder)
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func STSTDADDR() *helpers.SimpleOP {
	return stdAddrV12(storeStdAddrOp("STSTDADDR", helpers.BytesPrefix(0xFA, 0x52), false))
}
func STSTDADDRQ() *helpers.SimpleOP {
	return stdAddrV12(storeStdAddrOp("STSTDADDRQ", helpers.BytesPrefix(0xFA, 0x53), true))
}

func storeOptStdAddrOp(name string, prefix helpers.BitPrefix, quiet bool) *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if err := checkStackDepth(state, 2); err != nil {
				return err
			}

			builder, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			raw, err := state.Stack.PopAny()
			if err != nil {
				return err
			}
			if raw == nil {
				if !builder.CanExtendBy(2, 0) {
					if !quiet {
						return vmerr.Error(vmerr.CodeCellOverflow)
					}
					if err = state.Stack.PushAny(nil); err != nil {
						return err
					}
					if err = state.Stack.PushOwnedBuilder(builder); err != nil {
						return err
					}
					return state.Stack.PushBool(true)
				}
				if err = builder.StoreUInt(0, 2); err != nil {
					return err
				}
				if quiet {
					if err = state.Stack.PushOwnedBuilder(builder); err != nil {
						return err
					}
					return state.Stack.PushBool(false)
				}
				return state.Stack.PushOwnedBuilder(builder)
			}
			addrSlice, ok := raw.(*cell.Slice)
			if !ok || addrSlice == nil {
				if !quiet {
					return vmerr.Error(vmerr.CodeTypeCheck, "not a cell slice")
				}

				if state.GlobalVersion >= 14 {
					err = state.Stack.PushOwnedValue(raw)
				} else {
					// Legacy TVM stored a slice-typed null reference rather than the original value.
					err = state.Stack.PushOwnedValue((*cell.Slice)(nil))
				}
				if err != nil {
					return err
				}
				if err = state.Stack.PushOwnedBuilder(builder); err != nil {
					return err
				}
				return state.Stack.PushBool(true)
			}
			isStd := isValidStdMsgAddr(addrSlice, state.GlobalVersion)
			if !builder.CanExtendBy(uint(addrSlice.BitsLeft()), uint(addrSlice.RefsNum())) || !isStd {
				if !quiet {
					if !isStd {
						return vmerr.Error(vmerr.CodeCellOverflow, "not a MsgAddressInt")
					}
					return vmerr.Error(vmerr.CodeCellOverflow)
				}
				if err = state.Stack.PushOwnedSlice(addrSlice); err != nil {
					return err
				}
				if err = state.Stack.PushOwnedBuilder(builder); err != nil {
					return err
				}
				return state.Stack.PushBool(true)
			}
			if err = builder.StoreSliceFrom(addrSlice); err != nil {
				return err
			}
			if quiet {
				if err = state.Stack.PushOwnedBuilder(builder); err != nil {
					return err
				}
				return state.Stack.PushBool(false)
			}
			return state.Stack.PushOwnedBuilder(builder)
		},
		Name:      name,
		BitPrefix: prefix,
	}
}

func STOPTSTDADDR() *helpers.SimpleOP {
	return stdAddrV12(storeOptStdAddrOp("STOPTSTDADDR", helpers.BytesPrefix(0xFA, 0x54), false))
}
func STOPTSTDADDRQ() *helpers.SimpleOP {
	return stdAddrV12(storeOptStdAddrOp("STOPTSTDADDRQ", helpers.BytesPrefix(0xFA, 0x55), true))
}

func installAction(state *vm.State, build func(*cell.Builder) error) error {
	b := cell.BeginCell()
	if err := b.StoreRefUncheckedDepth(state.Reg.D[1]); err != nil {
		return vmerr.Error(vmerr.CodeCellOverflow, err.Error())
	}
	if err := build(b); err != nil {
		return vmerr.Error(vmerr.CodeCellOverflow, err.Error())
	}
	// the cell-create charge happens before the cell is actually built, so a
	// finalization failure (depth limit) still costs it — and an exhausted gas
	// meter reports out-of-gas rather than a cell overflow
	if err := state.Cells.RegisterCellCreate(); err != nil {
		return err
	}
	action, err := b.EndCellSpecial(false)
	if err != nil {
		return vmerr.Error(vmerr.CodeCellOverflow, err.Error())
	}
	state.Reg.D[1] = action
	return nil
}

func RAWRESERVE() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			maxMode := int64(31)
			if state.GlobalVersion < 4 {
				maxMode = 15
			}
			f, err := state.Stack.PopIntRangeInt64(0, maxMode)
			if err != nil {
				return err
			}
			x, err := state.Stack.PopIntFinite()
			if err != nil {
				return err
			}
			if x.Sign() < 0 {
				return vmerr.Error(vmerr.CodeRangeCheck, "amount of nanograms must be non-negative")
			}
			return installAction(state, func(b *cell.Builder) error {
				if err = b.StoreUInt(0x36e6b809, 32); err != nil {
					return err
				}
				if err = b.StoreUInt(uint64(f), 8); err != nil {
					return err
				}
				if err = b.StoreBigCoins(x); err != nil {
					return err
				}
				return b.StoreMaybeRefUncheckedDepth(nil)
			})
		},
		Name:      "RAWRESERVE",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x02),
	}
}

func RAWRESERVEX() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 3 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			maxMode := int64(31)
			if state.GlobalVersion < 4 {
				maxMode = 15
			}
			f, err := state.Stack.PopIntRangeInt64(0, maxMode)
			if err != nil {
				return err
			}
			y, err := state.Stack.PopMaybeCell()
			if err != nil {
				return err
			}
			x, err := state.Stack.PopIntFinite()
			if err != nil {
				return err
			}
			if x.Sign() < 0 {
				return vmerr.Error(vmerr.CodeRangeCheck, "amount of nanograms must be non-negative")
			}
			return installAction(state, func(b *cell.Builder) error {
				if err = b.StoreUInt(0x36e6b809, 32); err != nil {
					return err
				}
				if err = b.StoreUInt(uint64(f), 8); err != nil {
					return err
				}
				if err = b.StoreBigCoins(x); err != nil {
					return err
				}
				return b.StoreMaybeRefUncheckedDepth(y)
			})
		},
		Name:      "RAWRESERVEX",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x03),
	}
}

func SETCODE() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			code, err := state.Stack.PopCell()
			if err != nil {
				return err
			}
			return installAction(state, func(b *cell.Builder) error {
				if err = b.StoreUInt(0xAD4DE08E, 32); err != nil {
					return err
				}
				return b.StoreRefUncheckedDepth(code)
			})
		},
		Name:      "SETCODE",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x04),
	}
}

func popLibMode(state *vm.State) (int64, error) {
	maxMode := int64(31)
	if state.GlobalVersion < 4 {
		maxMode = 2
	}
	mode, err := state.Stack.PopIntRangeInt64(0, maxMode)
	if err != nil {
		return 0, err
	}
	if state.GlobalVersion >= 4 && (mode&^16) > 2 {
		return 0, vmerr.Error(vmerr.CodeRangeCheck)
	}
	return mode, nil
}

func SETLIBCODE() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			mode, err := popLibMode(state)
			if err != nil {
				return err
			}
			code, err := state.Stack.PopCell()
			if err != nil {
				return err
			}
			return installAction(state, func(b *cell.Builder) error {
				if err = b.StoreUInt(0x26FA1DD4, 32); err != nil {
					return err
				}
				if err = b.StoreUInt(uint64(mode*2+1), 8); err != nil {
					return err
				}
				return b.StoreRefUncheckedDepth(code)
			})
		},
		Name:      "SETLIBCODE",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x06),
	}
}

func CHANGELIB() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			mode, err := popLibMode(state)
			if err != nil {
				return err
			}
			hash, err := state.Stack.PopIntFinite()
			if err != nil {
				return err
			}
			if hash.Sign() < 0 || hash.BitLen() > 256 {
				return vmerr.Error(vmerr.CodeRangeCheck, "library hash must be non-negative")
			}
			return installAction(state, func(b *cell.Builder) error {
				if err = b.StoreUInt(0x26FA1DD4, 32); err != nil {
					return err
				}
				if err = b.StoreUInt(uint64(mode*2), 8); err != nil {
					return err
				}
				return b.StoreBigUInt(hash, 256)
			})
		},
		Name:      "CHANGELIB",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x07),
	}
}

func addressFromSlice(sl *cell.Slice) (*address.Address, error) {
	if sl == nil {
		return nil, vmerr.Error(vmerr.CodeTypeCheck)
	}
	return sl.Copy().LoadAddr()
}

// sendMsgMyAddrSlice reads the own-address parameter the way the message
// estimator does: only "is a slice" is enforced, the content is read loosely.
func sendMsgMyAddrSlice(state *vm.State) (*cell.Slice, error) {
	v, err := state.GetParam(8)
	if err != nil {
		return nil, err
	}
	sl, ok := v.(*cell.Slice)
	if !ok || sl == nil {
		return nil, vmerr.Error(vmerr.CodeTypeCheck, "invalid param MYADDR")
	}
	return sl, nil
}

// sendMsgAddrWorkchain extracts the workchain from an address slice the way
// the message estimator does: only the leading internal-address bit is
// enforced, everything after is read loosely and a truncated workchain field
// collapses to 0.
func sendMsgAddrWorkchain(cs *cell.Slice) (int64, error) {
	if v, err := cs.LoadUInt(1); err != nil || v != 1 {
		return 0, vmerr.Error(vmerr.CodeRangeCheck, "not an internal MsgAddress")
	}
	fetchU := func(n uint) uint64 {
		if cs.BitsLeft() < n {
			return ^uint64(0) // fetch_ulong_eof
		}
		v, _ := cs.LoadUInt(n)
		return v
	}
	isVar := fetchU(1) != 0
	if fetchU(1) == 1 { // maybe Anycast
		if cs.BitsLeft() >= 5 {
			depth, _ := cs.LoadUInt(5)
			if depth <= 30 && cs.BitsLeft() >= uint(depth) {
				_ = cs.SkipBits(uint(depth))
			}
		}
	}
	width := uint(8)
	if isVar {
		if cs.BitsLeft() >= 9 {
			_ = cs.SkipBits(9)
		}
		width = 32
	}
	if cs.BitsLeft() < width {
		return 0, nil // (int)fetch_long_eof truncates to 0
	}
	v, err := cs.LoadBigInt(width)
	if err != nil {
		return 0, nil
	}
	return v.Int64(), nil
}

func getSizeLimitsMaxMsgCells(state *vm.State) (uint64, error) {
	if state.GlobalVersion < 6 {
		return 1 << 13, nil
	}

	cfg, err := state.GetUnpackedConfigTuple()
	if err != nil {
		return 0, err
	}
	v, err := cfg.RawIndex(6)
	if err != nil {
		return 0, err
	}
	sl, ok := v.(*cell.Slice)
	if !ok || sl == nil {
		return 1 << 13, nil
	}
	// all three record versions are accepted, and the record must consume the
	// config slice exactly
	maxCells, err := parseSizeLimitsMaxMsgCells(sl.Copy())
	if err != nil {
		return 0, err
	}
	return maxCells, nil
}

func parseSizeLimitsMaxMsgCells(sl *cell.Slice) (uint64, error) {
	invalid := vmerr.Error(vmerr.CodeCellUnderflow, "configuration parameter 43 is invalid")

	tag, err := sl.PreloadUInt(8)
	if err != nil {
		return 0, invalid
	}

	var maxCells uint32
	switch tag {
	case 0x01:
		var v tlb.SizeLimitsConfigV1
		if err = tlb.LoadFromCell(&v, sl); err != nil {
			return 0, invalid
		}
		maxCells = v.MaxMsgCells
	case 0x02:
		var v tlb.SizeLimitsConfigV2
		if err = tlb.LoadFromCell(&v, sl); err != nil {
			return 0, invalid
		}
		maxCells = v.MaxMsgCells
	case 0x03:
		var v tlb.SizeLimitsConfigV3
		if err = tlb.LoadFromCell(&v, sl); err != nil {
			return 0, invalid
		}
		maxCells = v.MaxMsgCells
	default:
		return 0, invalid
	}
	// the record must consume the config slice exactly
	if sl.BitsLeft() != 0 || sl.RefsNum() != 0 {
		return 0, invalid
	}
	return uint64(maxCells), nil
}

func getSendMsgPrices(state *vm.State, isMasterchain bool) (*tlb.ConfigMsgForwardPrices, error) {
	if state.GlobalVersion >= 6 {
		idx := 5
		if isMasterchain {
			idx = 4
		}
		cfg, err := state.GetUnpackedConfigTuple()
		if err != nil {
			return nil, err
		}
		v, err := cfg.RawIndex(idx)
		if err != nil {
			return nil, err
		}
		sl, ok := v.(*cell.Slice)
		if !ok || sl == nil {
			return nil, vmerr.Error(vmerr.CodeUnknown, "invalid prices config")
		}
		return parseTonMsgPrices(sl)
	}

	param := tlb.ConfigParamMsgForwardPricesBasechain
	if isMasterchain {
		param = tlb.ConfigParamMsgForwardPricesMasterchain
	}
	rootAny, err := state.GetParam(9)
	if err != nil {
		return nil, err
	}
	root, _ := rootAny.(*cell.Cell)
	if root == nil {
		return nil, vmerr.Error(vmerr.CodeUnknown, "invalid prices config")
	}
	pricesCell, err := loadConfigValueFromRoot(state, root, new(big.Int).SetUint64(uint64(param)))
	if err != nil {
		return nil, err
	}
	if pricesCell == nil {
		return nil, vmerr.Error(vmerr.CodeUnknown, "invalid prices config")
	}
	pricesSlice, err := pricesCell.BeginParse()
	if err != nil {
		return nil, vmerr.Error(vmerr.CodeCellUnderflow, err.Error())
	}
	return parseTonMsgPrices(pricesSlice)
}

func addMessageTailStorage(stat *storageStat, msgCell *cell.Cell, skipFirstRefs int) (bool, error) {
	var root cell.Slice
	if stat.state != nil {
		// the estimator loads the message root a second time here: it is
		// charged again at the reload price and specials resolve
		if err := stat.state.Cells.BeginParseIntoWithTrace(msgCell, msgCell.Trace(), &root); err != nil {
			return false, err
		}
	} else {
		if err := msgCell.BeginParseInto(&root); err != nil {
			return false, err
		}
	}
	if err := root.SkipBits(root.BitsLeft()); err != nil {
		return false, err
	}
	if skipFirstRefs > 0 {
		if err := root.SkipBitsAndRefs(0, skipFirstRefs); err != nil {
			return false, err
		}
	}
	return stat.addSlice(&root)
}

type sendMsgLayout struct {
	initExists     bool
	initInRef      bool
	initBits       uint
	initRefs       int
	bodyInRef      bool
	bodyBits       uint
	bodyRefs       int
	extraFlagsBits uint
}

func loadSendMsgLayout(state *vm.State, msgCell *cell.Cell) (sendMsgLayout, error) {
	var root cell.Slice
	if state != nil {
		if err := state.Cells.BeginParseAlreadyLoadedNoCreateIntoWithTrace(msgCell, msgCell.Trace(), &root); err != nil {
			return sendMsgLayout{}, err
		}
	} else {
		if err := msgCell.BeginParseInto(&root); err != nil {
			return sendMsgLayout{}, err
		}
	}

	isExternal, err := root.LoadBoolBit()
	if err != nil {
		return sendMsgLayout{}, err
	}
	if isExternal {
		isOut, err := root.LoadBoolBit()
		if err != nil {
			return sendMsgLayout{}, err
		}
		if !isOut {
			return sendMsgLayout{}, vmerr.Error(vmerr.CodeUnknown, "external inbound message is not relaxed")
		}
		if _, err = root.LoadAddr(); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadAddr(); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadUInt(64); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadUInt(32); err != nil {
			return sendMsgLayout{}, err
		}
	} else {
		if err = root.SkipBits(3); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadAddr(); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadAddr(); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadBigCoins(); err != nil {
			return sendMsgLayout{}, err
		}
		hasExtra, err := root.LoadBoolBit()
		if err != nil {
			return sendMsgLayout{}, err
		}
		if hasExtra {
			if _, err = root.LoadRefCell(); err != nil {
				return sendMsgLayout{}, err
			}
		}
		extraFlagsBefore := root.BitsLeft()
		if _, err = root.LoadVarUInt(16); err != nil {
			return sendMsgLayout{}, err
		}
		layout := sendMsgLayout{extraFlagsBits: extraFlagsBefore - root.BitsLeft()}
		if _, err = root.LoadBigCoins(); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadUInt(64); err != nil {
			return sendMsgLayout{}, err
		}
		if _, err = root.LoadUInt(32); err != nil {
			return sendMsgLayout{}, err
		}
		return loadSendMsgInitBodyLayout(&root, layout)
	}

	return loadSendMsgInitBodyLayout(&root, sendMsgLayout{})
}

func loadSendMsgInitBodyLayout(root *cell.Slice, layout sendMsgLayout) (sendMsgLayout, error) {
	initPrefix := root.Copy()
	initExists, err := initPrefix.LoadBoolBit()
	if err != nil {
		return sendMsgLayout{}, err
	}
	layout.initExists = initExists
	if initExists {
		layout.initInRef, err = initPrefix.LoadBoolBit()
		if err != nil {
			return sendMsgLayout{}, err
		}
	}
	initBitsBefore, initRefsBefore := root.BitsLeft(), root.RefsNum()
	var init tlb.MessageRelaxedStateInit
	if err = init.LoadFromCell(root); err != nil {
		return sendMsgLayout{}, err
	}
	layout.initBits = initBitsBefore - root.BitsLeft()
	layout.initRefs = initRefsBefore - root.RefsNum()

	bodyPrefix := root.Copy()
	layout.bodyInRef, err = bodyPrefix.LoadBoolBit()
	if err != nil {
		return sendMsgLayout{}, err
	}
	bodyBitsBefore, bodyRefsBefore := root.BitsLeft(), root.RefsNum()
	var body tlb.MessageRelaxedBody
	if err = body.LoadFromCell(root); err != nil {
		return sendMsgLayout{}, err
	}
	layout.bodyBits = bodyBitsBefore - root.BitsLeft()
	layout.bodyRefs = bodyRefsBefore - root.RefsNum()
	if root.BitsLeft() != 0 || root.RefsNum() != 0 {
		return sendMsgLayout{}, vmerr.Error(vmerr.CodeUnknown, "relaxed message has trailing data")
	}
	return layout, nil
}

const sendMsgInvalidStoredCoinsBits uint = 0x80000004

func sendMsgStoredCoinsBits(value *big.Int, nan bool) uint {
	if nan || value != nil && value.Sign() < 0 {
		// BigInt256::bit_size(false) returns INT_MAX for an invalid or negative
		// integer. SENDMSG then performs this unsigned byte rounding.
		return sendMsgInvalidStoredCoinsBits
	}
	if value == nil {
		return 4
	}
	return 4 + uint((value.BitLen()+7)&^7)
}

func sendMsgForwardFeeShort(prices *tlb.ConfigMsgForwardPrices, cells, bits uint64) uint64 {
	bitHi, bitLo := mathbits.Mul64(prices.BitPrice, bits)
	cellHi, cellLo := mathbits.Mul64(prices.CellPrice, cells)
	lo, carry := mathbits.Add64(bitLo, cellLo, 0)
	hi, _ := mathbits.Add64(bitHi, cellHi, carry)
	lo, carry = mathbits.Add64(lo, 0xFFFF, 0)
	hi, _ = mathbits.Add64(hi, 0, carry)

	return prices.LumpPrice + (lo>>16 | hi<<48)
}

func sendMsgIHRFeeShort(fwdFee uint64, factor uint32) uint64 {
	hi, lo := mathbits.Mul64(fwdFee, uint64(factor))
	return lo>>16 | hi<<48
}

func sendMsgBigOrZero(value *big.Int) *big.Int {
	if value == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(value)
}

func sendMsgAddressBits(addr *address.Address) (uint, error) {
	builder := cell.BeginCell()
	if err := builder.StoreAddr(addr); err != nil {
		return 0, err
	}
	return builder.BitsUsed(), nil
}

func sendMsgTupleAmount(state *vm.State, idx int, name string) (*big.Int, bool, bool, error) {
	v, err := state.GetParam(idx)
	if err != nil {
		return nil, false, false, err
	}
	balance, ok := v.(tuple.Tuple)
	if !ok || balance.IsNull() {
		return nil, false, false, vmerr.Error(vmerr.CodeTypeCheck, "invalid param "+name)
	}
	amountAny, err := balance.Index(0)
	if err != nil {
		return nil, false, false, err
	}
	var amount *big.Int
	amountNaN := false
	switch x := amountAny.(type) {
	case *big.Int:
		amount = x
	case vm.NaN:
		amountNaN = true
	default:
		return nil, false, false, vmerr.Error(vmerr.CodeTypeCheck, "invalid param "+name)
	}

	hasExtra := false
	if state.GlobalVersion < 10 {
		extraAny, err := balance.Index(1)
		if err != nil {
			return nil, false, false, err
		}
		extra, ok := extraAny.(*cell.Cell)
		hasExtra = ok && extra != nil
	}
	return amount, amountNaN, hasExtra, nil
}

func SENDMSG() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			modeVal, err := state.Stack.PopIntRangeInt64(0, 2047)
			if err != nil {
				return err
			}
			send := modeVal&1024 == 0
			mode := modeVal &^ 1024
			if mode >= 256 {
				return vmerr.Error(vmerr.CodeRangeCheck)
			}
			msgCell, err := state.Stack.PopCell()
			if err != nil {
				return err
			}

			// the root is loaded through the regular VM cell path: library
			// cells resolve, pruned cells fail with a cell underflow and
			// virtualization aborts propagate
			var msgSlice cell.Slice
			if err = state.Cells.BeginParseIntoWithTrace(msgCell, msgCell.Trace(), &msgSlice); err != nil {
				return err
			}
			resolvedRoot := msgSlice.BaseCell()
			var msg tlb.MessageRelaxed
			if err = tlb.LoadFromCell(&msg, &msgSlice); err != nil {
				return vmerr.Error(vmerr.CodeUnknown, "invalid message")
			}
			// the message layout constrains the destination kind: an internal
			// address for internal messages, an external one for outbound
			// external messages
			destType := address.NoneAddress
			if msg.Info.DstAddr != nil {
				destType = msg.Info.DstAddr.Type()
			}
			switch msg.MsgType {
			case tlb.MsgTypeInternal:
				if destType != address.StdAddress && destType != address.VarAddress {
					return vmerr.Error(vmerr.CodeUnknown, "invalid message")
				}
			case tlb.MsgTypeExternalOut:
				if destType != address.NoneAddress && destType != address.ExtAddress {
					return vmerr.Error(vmerr.CodeUnknown, "invalid message")
				}
			}
			layout, err := loadSendMsgLayout(state, resolvedRoot)
			if err != nil {
				return vmerr.Error(vmerr.CodeUnknown, "invalid message")
			}

			myAddrSlice, err := sendMsgMyAddrSlice(state)
			if err != nil {
				return err
			}
			myWorkchain, err := sendMsgAddrWorkchain(myAddrSlice.Copy())
			if err != nil {
				return err
			}
			isMasterchain := myWorkchain == -1
			if msg.MsgType == tlb.MsgTypeInternal && msg.Info.DstAddr != nil && msg.Info.DstAddr.Workchain() == -1 {
				isMasterchain = true
			}
			prices, err := getSendMsgPrices(state, isMasterchain)
			if err != nil {
				return err
			}
			maxCells, err := getSizeLimitsMaxMsgCells(state)
			if err != nil {
				return err
			}
			stat := newStorageStat(maxCells, state)
			skipRefs := 0
			if state.GlobalVersion >= 10 && msg.Info.HasExtraCurrencies() {
				skipRefs = 1
			}
			_, err = addMessageTailStorage(stat, msgCell, skipRefs)
			if err != nil {
				return err
			}
			// A false result means the configured cell limit was reached. TVM still
			// computes the fee from the statistics collected up to that limit.

			value := sendMsgBigOrZero(msg.Info.Amount)
			valueNaN := false
			haveExtraCurrencies := msg.Info.HasExtraCurrencies()
			if msg.MsgType == tlb.MsgTypeInternal {
				if mode&128 != 0 {
					var balanceHasExtra bool
					value, valueNaN, balanceHasExtra, err = sendMsgTupleAmount(state, 7, "BALANCE")
					if err != nil {
						return err
					}
					haveExtraCurrencies = haveExtraCurrencies || balanceHasExtra
				} else if mode&64 != 0 {
					incomingValue, incomingNaN, incomingHasExtra, err := sendMsgTupleAmount(state, 11, "INCOMINGVALUE")
					if err != nil {
						return err
					}
					if valueNaN || incomingNaN {
						value = nil
						valueNaN = true
					} else {
						value = new(big.Int).Add(value, incomingValue)
					}
					haveExtraCurrencies = haveExtraCurrencies || incomingHasExtra
				}
			}

			ihr := new(big.Int)
			fwd := new(big.Int)
			ihrDisabled := msg.MsgType != tlb.MsgTypeInternal || msg.Info.IHRDisabled || state.GlobalVersion >= 11
			computeFees := func() {
				computedFwd := new(big.Int).SetUint64(sendMsgForwardFeeShort(prices, stat.cells, stat.bits))
				computedIHR := new(big.Int)
				if !ihrDisabled {
					computedIHR.SetUint64(sendMsgIHRFeeShort(computedFwd.Uint64(), prices.IHRFactor))
				}

				fwd = computedFwd
				ihr = computedIHR
				if msg.MsgType == tlb.MsgTypeInternal && state.GlobalVersion < 14 {
					fwd = maxBig(fwd, msg.Info.FwdFee)
					if !ihrDisabled && state.GlobalVersion < 12 {
						ihr = maxBig(ihr, msg.Info.ExtraFlags)
					}
				}
			}
			computeFees()

			// the root-bits estimate counts the raw own-address slice bits,
			// trailing data included
			myAddrBits := myAddrSlice.BitsLeft()
			destAddrBits, err := sendMsgAddressBits(msg.Info.DstAddr)
			if err != nil {
				return err
			}
			msgRootBits := func() uint {
				var bits uint
				if msg.MsgType == tlb.MsgTypeExternalOut {
					bits = 2 + myAddrBits + destAddrBits + 32 + 64
				} else {
					fwdFeeFirst := new(big.Int).Rsh(mulBigUint64(fwd, uint64(prices.FirstFrac)), 16)
					remainingFwdFee := new(big.Int).Sub(fwd, fwdFeeFirst)
					bits = 4 + myAddrBits + destAddrBits + sendMsgStoredCoinsBits(value, valueNaN) + 1 + 32 + 64
					bits += sendMsgStoredCoinsBits(remainingFwdFee, false)
					if state.GlobalVersion >= 12 {
						bits += layout.extraFlagsBits
					} else {
						bits += sendMsgStoredCoinsBits(ihr, false)
					}
				}
				bits++
				if layout.initExists {
					bits++
					if !layout.initInRef {
						bits += layout.initBits - 2
					}
				}
				bits++
				if !layout.bodyInRef {
					bits += layout.bodyBits - 1
				}
				return bits
			}
			msgRootRefs := func() uint {
				var refs uint
				if msg.MsgType == tlb.MsgTypeInternal && haveExtraCurrencies {
					refs++
				}
				if layout.initExists {
					if layout.initInRef {
						refs++
					} else {
						refs += uint(layout.initRefs)
					}
				}
				if layout.bodyInRef {
					refs++
				} else {
					refs += uint(layout.bodyRefs)
				}
				return refs
			}
			if layout.initExists && !layout.initInRef && (msgRootBits() > 1023 || msgRootRefs() > 4) {
				layout.initInRef = true
				stat.cells++
				stat.bits += uint64(layout.initBits - 2)
				computeFees()
			}
			if !layout.bodyInRef && (msgRootBits() > 1023 || msgRootRefs() > 4) {
				layout.bodyInRef = true
				stat.cells++
				stat.bits += uint64(layout.bodyBits - 1)
				computeFees()
			}

			totalFee := new(big.Int).Add(fwd, ihr)
			if err = state.Stack.PushInt(totalFee); err != nil {
				return err
			}
			if !send {
				return nil
			}
			return installAction(state, func(b *cell.Builder) error {
				return storeSendAction(b, uint8(mode), msgCell)
			})
		},
		Name:       "SENDMSG",
		BitPrefix:  helpers.BytesPrefix(0xFB, 0x08),
		MinVersion: 4,
	}
}
