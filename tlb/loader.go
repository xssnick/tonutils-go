package tlb

import (
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

type Magic struct{}

type Unmarshaler interface {
	LoadFromCell(loader *cell.Slice) error
}

// magicUnmarshaler lets internal manual decoders honor LoadFromCell's
// skipMagic option without changing the public Unmarshaler interface.
type magicUnmarshaler interface {
	loadFromCell(loader *cell.Slice, skipMagic bool) error
}

type ProofUnmarshaler interface {
	LoadFromCellAsProof(loader *cell.Slice) error
}

type Marshaller interface {
	ToCell() (*cell.Cell, error)
}

// Cache immutable metadata per type so both codecs can iterate fields
// with a single lookup, including nested structs.
type codecField struct {
	field    reflect.StructField
	settings []string
}

var codecFields sync.Map // reflect.Type -> []codecField

type magicInfo struct {
	bits  uint
	value uint64
}

var magicCache sync.Map
var allowedTypesCache sync.Map

func fieldsFor(t reflect.Type) []codecField {
	if fields, ok := codecFields.Load(t); ok {
		return fields.([]codecField)
	}

	fields := make([]codecField, t.NumField())
	for i := range fields {
		f := t.Field(i)
		tag := strings.TrimSpace(f.Tag.Get("tlb"))
		fields[i] = codecField{f, strings.Split(tag, " ")}
	}

	actual, _ := codecFields.LoadOrStore(t, fields)
	return actual.([]codecField)
}

func cachedAllowedTypes(settings []string, fieldName string) []string {
	allowed := settings[0]
	if len(settings) > 1 {
		allowed = strings.Join(settings, "")
	}
	if cached, ok := allowedTypesCache.Load(allowed); ok {
		return cached.([]string)
	}

	if !strings.HasPrefix(allowed, "[") || !strings.HasSuffix(allowed, "]") {
		panic("corrupted allowed list tag of field " + fieldName + ", should be [a,b,c], got " + allowed)
	}

	types := strings.Split(allowed[1:len(allowed)-1], ",")
	cached, _ := allowedTypesCache.LoadOrStore(allowed, types)
	return cached.([]string)
}

func cachedMagic(tag string) magicInfo {
	if cached, ok := magicCache.Load(tag); ok {
		return cached.(magicInfo)
	}

	var bits, base int
	if strings.HasPrefix(tag, "#") {
		base = 16
		bits = (len(tag) - 1) * 4
	} else if strings.HasPrefix(tag, "$") {
		base = 2
		bits = len(tag) - 1
	} else {
		panic("unknown magic value type in tag: " + tag)
	}

	if bits > 64 {
		panic("too big magic value type in tag")
	}

	magic, err := strconv.ParseUint(tag[1:], base, 64)
	if err != nil {
		panic("corrupted magic value in tag")
	}

	info := magicInfo{
		bits:  uint(bits),
		value: magic,
	}
	cached, _ := magicCache.LoadOrStore(tag, info)
	return cached.(magicInfo)
}

// LoadFromCell automatically parses slice based on struct tags
// ## N - means integer with N bits, if size <= 64 it loads to uint of any size, if > 64 it loads to *big.Int
// ^ - loads ref and calls recursively, if field type is *cell.Cell, it loads without parsing
// . - calls recursively to continue load from current loader (inner struct)
// dict [inline] N - loads dictionary with key size N, example: 'dict 256', inline option can be used if dict is Hashmap and not HashmapE.
//
//	NOTE: TLB Hashmap (non-E, the 'inline' form) cannot be empty by definition
//	(hm_edge always carries a node, only HashmapE has the hme_empty variant),
//	so serializing an empty dict with 'dict inline N' is refused with an error.
//	Use plain 'dict N' (HashmapE) for dictionaries that can be empty. This
//	commonly surfaces when serializing config-like structures whose TLB says
//	Hashmap: an empty dict simply has no valid representation there.
//
// bits N - loads bit slice N len to []byte
// bool - loads 1 bit boolean
// addr [std|ext] [required] - loads ton address
// string - loads ref with snake-encoded bytes to string or []byte
// array TAG - loads an array with next chunk refs last; TAG is the element tag, example: 'array ## 16'
// tolk_array TAG - loads a Tolk array<T> with next chunk refs first, example: 'tolk_array ## 16'
// var uint/int N - loads variable length integer
// maybe - reads 1 bit, and loads rest if its 1, can be used in combination with others only
// either [leave {bits},{refs}] X Y - reads 1 bit, if its 0 - loads X, if 1 - loads Y,
//
//	tries to serialize first condition, if not succeed (not enough free bits or refs), then second.
//	if 'leave' is specified, then after write it will additionally check specified
//	number of free bits and refs in cell.
//
// ?FieldName - Conditional field loading depending on boolean value of specified field.
// /            Specified field must be declared before tag usage, or it will be always false during loading
// Some tags can be combined, for example "dict 256", "maybe ^"
// Magic can be used to load first bits and check struct type, in tag can be specified magic number itself, in [#]HEX or [$]BIN format
// Example:
// _ Magic `tlb:"#deadbeef"
// _ Magic `tlb:"$1101"
func LoadFromCell(v any, loader *cell.Slice, skipMagic ...bool) error {
	budget := cell.DefaultDictWalkBudget
	return loadFromCell(v, loader, false, len(skipMagic) > 0 && skipMagic[0], &budget)
}

// LoadFromCellWithDictBudget shares budget across all dictionaries converted
// to Go maps by the struct-tag decoder, including maps in nested values.
// A manual Unmarshaler that starts a separate decode gets that call's budget.
func LoadFromCellWithDictBudget(v any, loader *cell.Slice, budget *cell.DictWalkBudget, skipMagic ...bool) error {
	return loadFromCell(v, loader, false, len(skipMagic) > 0 && skipMagic[0], budget)
}

// Parse automatically parses cell based on struct tags
// ## N - means integer with N bits, if size <= 64 it loads to uint of any size, if > 64 it loads to *big.Int
// ^ - loads ref and calls recursively, if field type is *cell.Cell, it loads without parsing
// . - calls recursively to continue load from current loader (inner struct)
// dict [inline] N - loads dictionary with key size N, example: 'dict 256', inline option can be used if dict is Hashmap and not HashmapE.
//
//	NOTE: TLB Hashmap (non-E, the 'inline' form) cannot be empty by definition
//	(hm_edge always carries a node, only HashmapE has the hme_empty variant),
//	so serializing an empty dict with 'dict inline N' is refused with an error.
//	Use plain 'dict N' (HashmapE) for dictionaries that can be empty. This
//	commonly surfaces when serializing config-like structures whose TLB says
//	Hashmap: an empty dict simply has no valid representation there.
//
// bits N - loads bit slice N len to []byte
// bool - loads 1 bit boolean
// addr [std|ext] [required] - loads ton address
// string - loads ref with snake-encoded bytes to string or []byte
// array TAG - loads an array with next chunk refs last; TAG is the element tag, example: 'array ## 16'
// tolk_array TAG - loads a Tolk array<T> with next chunk refs first, example: 'tolk_array ## 16'
// var uint/int N - loads variable length integer
// maybe - reads 1 bit, and loads rest if its 1, can be used in combination with others only
// either [leave {bits},{refs}] X Y - reads 1 bit, if its 0 - loads X, if 1 - loads Y,
//
//	tries to serialize first condition, if not succeed (not enough free bits or refs), then second.
//	if 'leave' is specified, then after write it will additionally check specified
//	number of free bits and refs in cell.
//
// ?FieldName - Conditional field loading depending on boolean value of specified field.
// /            Specified field must be declared before tag usage, or it will be always false during loading
// Some tags can be combined, for example "dict 256", "maybe ^"
// Magic can be used to load first bits and check struct type, in tag can be specified magic number itself, in [#]HEX or [$]BIN format
// Example:
// _ Magic `tlb:"#deadbeef"
// _ Magic `tlb:"$1101"
func Parse(v any, c *cell.Cell) error {
	loader, err := c.BeginParse()
	if err != nil {
		return err
	}
	return LoadFromCell(v, loader)
}

func LoadFromCellAsProof(v any, loader *cell.Slice, skipMagic ...bool) error {
	budget := cell.DefaultDictWalkBudget
	return loadFromCell(v, loader, true, len(skipMagic) > 0 && skipMagic[0], &budget)
}

func loadFromCell(v any, slice *cell.Slice, skipProofBranches, skipMagic bool, budget *cell.DictWalkBudget) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("v should be a pointer and not nil")
	}
	rv = rv.Elem()

	// Decode common fixed layouts directly. Keep the tag decoder's exact
	// cursor and errors for malformed input.
	if !skipMagic && slice != nil {
		switch val := v.(type) {
		case *ConfigMsgForwardPrices:
			if val.loadComplete(slice) {
				return nil
			}
		case *ConfigStoragePrices:
			if val.loadComplete(slice) {
				return nil
			}
		case *ValidatorAddr:
			if val.loadComplete(slice) {
				return nil
			}
		case *Validator:
			if val.loadComplete(slice) {
				return nil
			}
		}
	}

	if skipProofBranches {
		if ld, ok := v.(ProofUnmarshaler); ok {
			err := ld.LoadFromCellAsProof(slice)
			if err != nil {
				return fmt.Errorf("failed to load from proof cell for %s, using manual loader, err: %w", rv.Type().Name(), err)
			}
			return nil
		}
	}

	if ld, ok := v.(magicUnmarshaler); ok {
		if err := ld.loadFromCell(slice, skipMagic); err != nil {
			return fmt.Errorf("failed to load from cell for %s, using manual loader, err: %w", rv.Type().Name(), err)
		}
		return nil
	}

	if ld, ok := v.(Unmarshaler); ok {
		err := ld.LoadFromCell(slice)
		if err != nil {
			return fmt.Errorf("failed to load from cell for %s, using manual loader, err: %w", rv.Type().Name(), err)
		}
		return nil
	}

	fields := fieldsFor(rv.Type())
	for i := range fields {
		loader := slice
		structField := &fields[i].field
		parseType := structField.Type
		settings := fields[i].settings
		if len(settings) == 1 && settings[0] == "-" {
			continue
		}

		if len(settings) == 0 {
			continue
		}

		if settings[0][0] == '?' {
			// conditional tlb parse depending on some field value of this struct
			cond := rv.FieldByName(settings[0][1:])
			if !cond.Bool() {
				continue
			}
			settings = settings[1:]
		}

		if settings[0] == "maybe" {
			if parseType.Kind() != reflect.Pointer && parseType.Kind() != reflect.Interface && parseType.Kind() != reflect.Slice {
				return fmt.Errorf("maybe flag can only be applied to interface or pointer, field %s", structField.Name)
			}

			has, err := loader.LoadBoolBit()
			if err != nil {
				return fmt.Errorf("failed to load maybe for %s, err: %w", structField.Name, err)
			}

			if !has {
				if rv.Field(i).CanSet() {
					rv.Field(i).Set(reflect.Zero(structField.Type))
				}
				continue
			}
			settings = settings[1:]
		}

		if structField.Type.Kind() == reflect.Pointer && structField.Type.Elem().Kind() != reflect.Struct {
			// to same process both pointers and types
			parseType = parseType.Elem()
		}

		if settings[0] == "either" {
			settings = settings[1:]
			if len(settings) < 2 {
				panic("either tag should have 2 args")
			}

			if settings[0] == "leave" {
				settings = settings[1:]

				if len(settings) < 3 {
					panic("either tag should have 2 args and leave tag should have 1 arg")
				}
				// skip leave
				settings = settings[1:]
			}

			isSecond, err := loader.LoadBoolBit()
			if err != nil {
				return fmt.Errorf("failed to load maybe for %s, err: %w", structField.Name, err)
			}

			if !isSecond {
				settings = []string{settings[0]}
			} else {
				settings = []string{settings[1]}
			}
		}

		typeToLoad := structField.Type
		setVal := func(val reflect.Value) {
			if typeToLoad.Kind() == reflect.Pointer && val.Kind() != reflect.Pointer {
				nw := reflect.New(val.Type())

				if val.Type() != parseType {
					val = val.Convert(parseType)
				}

				nw.Elem().Set(val)
				val = nw
			} else if typeToLoad.Kind() != reflect.Pointer && val.Kind() == reflect.Pointer {
				val = val.Elem()
			}

			if typeToLoad == val.Type() {
				rv.Field(i).Set(val)
			} else {
				rv.Field(i).Set(val.Convert(typeToLoad))
			}
		}

		if settings[0] == "^" {
			if typeToLoad == cellType {
				ref, err := loader.LoadRefCell()
				if err != nil {
					return fmt.Errorf("failed to load ref for %s, err: %w", structField.Name, err)
				}
				if skipProofBranches && ref.GetType() == cell.PrunedCellType {
					continue
				}
				setVal(reflect.ValueOf(ref))
				continue
			}

			if skipProofBranches {
				ref, _, err := loader.PeekRefCellAtWithTrace(0)
				if err != nil {
					return fmt.Errorf("failed to load ref for %s, err: %w", structField.Name, err)
				}
				if ref.GetType() == cell.PrunedCellType {
					loader.SkipFirst(0, 1)
					continue
				}
			}

			settings = settings[1:]
			var refLoader cell.Slice
			if err := loader.LoadRefInto(&refLoader); err != nil {
				return fmt.Errorf("failed to load ref for %s, err: %w", structField.Name, err)
			}
			loader = &refLoader
		}

		if structField.Type.Kind() == reflect.Interface {
			for _, typ := range cachedAllowedTypes(settings, structField.Name) {
				t, ok := registered[typ]
				if !ok {
					panic("unregistered type " + typ)
				}

				if !checkMagic(t.Field(0).Tag.Get("tlb"), loader.Copy()) {
					continue
				}

				typeToLoad = t
				break
			}

			if typeToLoad == structField.Type {
				return fmt.Errorf("unexpected data to load, unknown magic")
			}
			settings = settings[:0]
		}

		if len(settings) == 0 || settings[0] == "." {
			if structField.Type == coinsType {
				// Commit only a successful read. A malformed amount still
				// goes through the tag codec for its exact cursor and error.
				probe := *loader
				if amount, err := loadCoins(&probe); err == nil {
					*loader = probe
					*rv.Field(i).Addr().Interface().(*Coins) = amount
					continue
				}
			}
			nVal, err := structLoad(typeToLoad, loader, false, skipProofBranches, budget)
			if err != nil {
				return fmt.Errorf("failed to load struct for %s, err: %w", structField.Name, err)
			}

			setVal(nVal)
			continue
		}

		// bits
		if settings[0] == "##" {
			num, err := strconv.ParseUint(settings[1], 10, 64)
			if err != nil {
				// we panic, because its developer's issue, need to fix tag
				panic("corrupted num bits in ## tag")
			}

			switch {
			case num <= 64:
				var x any
				switch parseType.Kind() {
				case reflect.Int64, reflect.Int32, reflect.Int16, reflect.Int8, reflect.Int:
					x, err = loader.LoadInt(uint(num))
					if err != nil {
						return fmt.Errorf("failed to load %s int %d, err: %w", structField.Name, num, err)
					}

					switch parseType.Kind() {
					case reflect.Int32:
						x = int32(x.(int64))
					case reflect.Int16:
						x = int16(x.(int64))
					case reflect.Int8:
						x = int8(x.(int64))
					case reflect.Int:
						x = int(x.(int64))
					}
				case reflect.Uint64, reflect.Uint32, reflect.Uint16, reflect.Uint8, reflect.Uint:
					x, err = loader.LoadUInt(uint(num))
					if err != nil {
						return fmt.Errorf("failed to load %s uint %d, err: %w", structField.Name, num, err)
					}

					switch parseType.Kind() {
					case reflect.Uint32:
						x = uint32(x.(uint64))
					case reflect.Uint16:
						x = uint16(x.(uint64))
					case reflect.Uint8:
						x = uint8(x.(uint64))
					case reflect.Uint:
						x = uint(x.(uint64))
					}
				default:
					if parseType == reflect.TypeOf(&big.Int{}) {
						x, err = loader.LoadBigInt(uint(num))
						if err != nil {
							return fmt.Errorf("failed to load bigint %d, err: %w", num, err)
						}
					} else {
						panic("unexpected field type for tag ## - " + parseType.String())
					}
				}

				setVal(reflect.ValueOf(x))
				continue
			case num <= 256:
				x, err := loader.LoadBigInt(uint(num))
				if err != nil {
					return fmt.Errorf("failed to load bigint %d, err: %w", num, err)
				}

				setVal(reflect.ValueOf(x))
				continue
			}
		} else if settings[0] == "addr" {
			x, err := loader.LoadAddr()
			if err != nil {
				return fmt.Errorf("failed to load address, err: %w", err)
			}
			if len(settings) > 1 {
				if err = checkAddressTag(x, settings); err != nil {
					return fmt.Errorf("invalid address for %s, err: %w", structField.Name, err)
				}
			}

			setVal(reflect.ValueOf(x))
			continue
		} else if settings[0] == "bool" {
			x, err := loader.LoadBoolBit()
			if err != nil {
				return fmt.Errorf("failed to load bool, err: %w", err)
			}

			setVal(reflect.ValueOf(x))
			continue
		} else if settings[0] == "bits" {
			num, err := strconv.Atoi(settings[1])
			if err != nil {
				// we panic, because its developer's issue, need to fix tag
				panic("corrupted num bits in bits tag")
			}

			x, err := loader.LoadSlice(uint(num))
			if err != nil {
				return fmt.Errorf("failed to load bits %d for field %s, err: %w", num, structField.Name, err)
			}

			setVal(reflect.ValueOf(x))
			continue
		} else if settings[0] == "string" {
			if err := checkStringTagType(parseType); err != nil {
				return fmt.Errorf("invalid string tag type for %s, err: %w", structField.Name, err)
			}

			ref, err := loader.LoadRefCell()
			if err != nil {
				return fmt.Errorf("failed to load string ref for %s, err: %w", structField.Name, err)
			}

			if skipProofBranches && ref.GetType() == cell.PrunedCellType {
				continue
			}

			refS, err := ref.BeginParse()
			if err != nil {
				return fmt.Errorf("failed to load string ref for %s, err: %w", structField.Name, err)
			}

			x, err := loadStringTagValue(parseType, refS)
			if err != nil {
				return fmt.Errorf("failed to load string for %s, err: %w", structField.Name, err)
			}

			setVal(x)
			continue
		} else if settings[0] == "array" || settings[0] == "tolk_array" {
			x, err := loadArrayTag(parseType, settings[1:], loader, skipProofBranches, settings[0] == "tolk_array", budget)
			if err != nil {
				return fmt.Errorf("failed to load array for %s, err: %w", structField.Name, err)
			}

			setVal(x)
			continue
		} else if parseType == reflect.TypeOf(Magic{}) {
			if skipMagic {
				// it can be skipped if parsed before in parent type, to determine child type
				continue
			}

			if !checkMagic(settings[0], loader) {
				return fmt.Errorf("magic is not correct for %s, want %s", rv.Type().String(), settings[0])
			}

			continue
		} else if settings[0] == "dict" {
			inline := false
			if settings[1] == "inline" {
				settings = settings[1:]
				inline = true
			}

			sz, err := strconv.ParseUint(settings[1], 10, 64)
			if err != nil {
				panic(fmt.Sprintf("cannot deserialize field '%s' as dict, bad size '%s'", structField.Name, settings[1]))
			}

			var dict *cell.Dictionary
			if inline {
				dict, err = loader.ToDict(uint(sz))
				if err != nil {
					return fmt.Errorf("failed to load dict for %s, err: %w", structField.Name, err)
				}
			} else {
				dict, err = loader.LoadDict(uint(sz))
				if err != nil {
					return fmt.Errorf("failed to load ref for %s, err: %w", structField.Name, err)
				}
			}

			if len(settings) < 4 || settings[2] != "->" {
				setVal(reflect.ValueOf(dict))
				continue
			}

			mv, err := prepareMap(settings, *structField, dict, sz, skipProofBranches, budget)
			if err != nil {
				return fmt.Errorf("failed to prepare map for %s, err: %w", structField.Name, err)
			}
			setVal(mv)
			continue
		} else if settings[0] == "var" {
			sz, err := strconv.Atoi(settings[2])
			if err != nil {
				panic(err.Error())
			}

			if settings[1] == "uint" {
				res, err := loader.LoadVarUInt(uint(sz))
				if err != nil {
					return fmt.Errorf("failed to load var uint: %w", err)
				}
				setVal(reflect.ValueOf(res))
				continue
			} else if settings[1] == "int" {
				res, err := loader.LoadVarInt(uint(sz))
				if err != nil {
					return fmt.Errorf("failed to load var int: %w", err)
				}
				setVal(reflect.ValueOf(res))
				continue
			} else {
				panic("var of type " + settings[1] + " is not supported")
			}
		}

		panic(fmt.Sprintf("cannot deserialize field '%s' as tag '%s'", structField.Name, structField.Tag.Get("tlb")))
	}

	return nil
}

func checkMagic(tag string, loader *cell.Slice) bool {
	magic := cachedMagic(tag)
	ldMagic, err := loader.LoadUInt(magic.bits)
	if err != nil {
		return false
	}
	return ldMagic == magic.value
}

func ToCell(v any) (*cell.Cell, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, fmt.Errorf("v should not be nil")
		}
		rv = rv.Elem()
	}

	if ld, ok := v.(Marshaller); ok {
		c, err := ld.ToCell()
		if err != nil {
			return nil, fmt.Errorf("failed to store to cell for %s, using manual storer, err: %w", reflect.TypeOf(v).PkgPath(), err)
		}
		return c, nil
	}

	root := cell.BeginCell()

	fields := fieldsFor(rv.Type())
next:
	for i := range fields {
		structField := &fields[i].field
		parseType := structField.Type
		fieldVal := rv.Field(i)
		settings := fields[i].settings
		if len(settings) == 1 && settings[0] == "-" {
			continue
		}

		if len(settings) == 0 {
			continue
		}

		if len(settings[0]) > 0 && settings[0][0] == '?' {
			// conditional tlb parse depending on some field value of this struct
			cond := rv.FieldByName(settings[0][1:])
			if !cond.Bool() {
				continue
			}
			settings = settings[1:]
		}

		if settings[0] == "maybe" {
			if structField.Type.Kind() != reflect.Pointer && structField.Type.Kind() != reflect.Interface && structField.Type.Kind() != reflect.Slice {
				return nil, fmt.Errorf("maybe flag can only be applied to interface or pointer, field %s", structField.Name)
			}

			if fieldVal.IsNil() {
				if err := root.StoreBoolBit(false); err != nil {
					return nil, fmt.Errorf("cannot store maybe bit: %w", err)
				}
				continue
			}

			if err := root.StoreBoolBit(true); err != nil {
				return nil, fmt.Errorf("cannot store maybe bit: %w", err)
			}
			settings = settings[1:]
		}

		if structField.Type.Kind() == reflect.Pointer && structField.Type.Elem().Kind() != reflect.Struct {
			// to same process both pointers and types
			parseType = parseType.Elem()
			fieldVal = fieldVal.Elem()
		}

		if settings[0] == "either" {
			settings = settings[1:]

			if len(settings) < 2 {
				panic("either tag should have 2 args")
			}

			leaveBits, leaveRefs := 0, 0
			if settings[0] == "leave" {
				settings = settings[1:]

				if len(settings) < 3 {
					panic("either tag should have 2 args and leave tag should have 1 arg")
				}

				spl := strings.Split(settings[0], ",")
				settings = settings[1:]

				val, err := strconv.ParseUint(spl[0], 10, 10)
				if err != nil {
					panic("invalid argument for either leave bits")
				}
				// set how many free bits we need to have after either written
				leaveBits = int(val)

				if len(spl) > 1 {
					val, err = strconv.ParseUint(spl[1], 10, 10)
					if err != nil {
						panic("invalid argument for either leave refs")
					}
					// set how many free efs we need to have after either written
					leaveRefs = int(val)
				}
			}

			// The common cell tail has no nested codec. Let its existing
			// writer choose the layout, retaining the generic code for
			// leave constraints, maximum depth and precise error paths.
			if structField.Type == cellType && settings[0] == "." && settings[1] == "^" &&
				leaveBits == 0 && leaveRefs == 0 && fieldVal.CanInterface() {
				body := fieldVal.Interface().(*cell.Cell)
				if body == nil || body.Depth() < maxInlineCellDepth {
					var tmp cell.Builder
					root.CopyInto(&tmp)
					if err := storeMessageBodyAs(&tmp, body, eitherAuto); err == nil {
						tmp.CopyInto(root)
						continue
					}
				}
			}

			// we try first option, if it is overflows then we try second
			for x := 0; x < 2; x++ {
				builder := cell.BeginCell()
				if err := storeField([]string{settings[x]}, builder, structField, fieldVal, parseType); err != nil {
					return nil, fmt.Errorf("failed to serialize field %s to cell as either %d: %w", structField.Name, x, err)
				}

				var tmp cell.Builder
				candidate := root.CopyInto(&tmp)
				if err := candidate.StoreUInt(uint64(x), 1); err != nil {
					if x == 0 {
						continue
					}
					return nil, fmt.Errorf("cannot store either bit: %w", err)
				}
				if err := candidate.StoreBuilder(builder); err != nil {
					if x == 0 {
						continue
					}
					return nil, fmt.Errorf("failed to concat builder of field %s to cell as either %d: %w", structField.Name, x, err)
				}

				if int(candidate.BitsLeft()) < leaveBits || int(candidate.RefsLeft()) < leaveRefs {
					continue
				}

				candidate.CopyInto(root)
				continue next
			}

			return nil, fmt.Errorf("failed to serialize either field %s to cell: no valid options", structField.Name)
		}

		if err := storeField(settings, root, structField, fieldVal, parseType); err != nil {
			return nil, fmt.Errorf("failed to serialize field %s to cell: %w", structField.Name, err)
		}
	}

	return root.EndCell(), nil
}

func storeField(settings []string, root *cell.Builder, structField *reflect.StructField, fieldVal reflect.Value, parseType reflect.Type) error {
	builder := root

	asRef := false
	if settings[0] == "^" {
		if cellType == parseType {
			// store cell as ref directly
			if err := root.StoreRef(fieldVal.Interface().(*cell.Cell)); err != nil {
				return fmt.Errorf("failed to store cell to ref for %s, err: %w", structField.Name, err)
			}
			return nil
		}

		asRef = true
		settings = settings[1:]
		builder = cell.BeginCell()
	}

	if structField.Type.Kind() == reflect.Interface {
		t := fieldVal.Elem().Type()
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}

		found := false
		for _, typ := range cachedAllowedTypes(settings, structField.Name) {
			if t.Name() == typ {
				found = true
				break
			}
		}

		if !found {
			return fmt.Errorf("unexpected data to serialize, not registered magic in tag for %s", t.String())
		}
		settings = settings[:0]
	}

	if len(settings) == 0 || settings[0] == "." {
		// An inline amount is a VarUInteger16. Avoid building, hashing
		// and copying an intermediate cell for a value written in place.
		if !asRef && structField.Type == coinsType {
			amount := fieldVal.Interface().(Coins)
			if v := amount.nanoValue(); v.Sign() >= 0 && !tooBigForVarUint16(v) {
				if err := storeCoins(builder, amount); err != nil {
					return fmt.Errorf("failed to store cell to builder for %s, err: %w", structField.Name, err)
				}
				return nil
			}
		}
		c, err := structStore(fieldVal, structField.Type.Name())
		if err != nil {
			return err
		}

		var inline cell.Builder
		err = builder.StoreBuilder(c.ToBuilderInto(&inline))
		if err != nil {
			return fmt.Errorf("failed to store cell to builder for %s, err: %w", structField.Name, err)
		}
	} else if settings[0] == "##" {
		num, err := strconv.ParseUint(settings[1], 10, 64)
		if err != nil {
			// we panic, because its developer's issue, need to fix tag
			panic("corrupted num bits in ## tag")
		}

		switch {
		case num <= 64:
			switch parseType.Kind() {
			case reflect.Int64, reflect.Int32, reflect.Int16, reflect.Int8, reflect.Int:
				err = builder.StoreInt(fieldVal.Int(), uint(num))
				if err != nil {
					return fmt.Errorf("failed to store int %d, err: %w", num, err)
				}
			case reflect.Uint64, reflect.Uint32, reflect.Uint16, reflect.Uint8, reflect.Uint:
				err = builder.StoreUInt(fieldVal.Uint(), uint(num))
				if err != nil {
					return fmt.Errorf("failed to store int %d, err: %w", num, err)
				}
			default:
				if parseType == reflect.TypeOf(&big.Int{}) {
					err = builder.StoreBigInt(fieldVal.Interface().(*big.Int), uint(num))
					if err != nil {
						return fmt.Errorf("failed to store bigint %d, err: %w", num, err)
					}
				} else {
					panic("unexpected field type for tag ## - " + parseType.String())
				}
			}
		case num <= 256:
			err := builder.StoreBigInt(fieldVal.Interface().(*big.Int), uint(num))
			if err != nil {
				return fmt.Errorf("failed to store bigint %d, err: %w", num, err)
			}
		}
	} else if settings[0] == "addr" {
		addr := fieldVal.Interface().(*address.Address)
		if len(settings) > 1 {
			if err := checkAddressTag(addr, settings); err != nil {
				return fmt.Errorf("invalid address, err: %w", err)
			}
		}

		err := builder.StoreAddr(addr)
		if err != nil {
			return fmt.Errorf("failed to store address, err: %w", err)
		}
	} else if settings[0] == "bool" {
		err := builder.StoreBoolBit(fieldVal.Bool())
		if err != nil {
			return fmt.Errorf("failed to store bool, err: %w", err)
		}
	} else if settings[0] == "bits" {
		num, err := strconv.Atoi(settings[1])
		if err != nil {
			// we panic, because its developer's issue, need to fix tag
			panic("corrupted num bits in bits tag")
		}

		err = builder.StoreSlice(fieldVal.Bytes(), uint(num))
		if err != nil {
			return fmt.Errorf("failed to store bits %d, err: %w", num, err)
		}
	} else if settings[0] == "string" {
		ref, err := stringTagToCell(fieldVal, parseType)
		if err != nil {
			return fmt.Errorf("failed to store string for %s, err: %w", structField.Name, err)
		}
		if err = builder.StoreRef(ref); err != nil {
			return fmt.Errorf("failed to store string ref for %s, err: %w", structField.Name, err)
		}
	} else if settings[0] == "array" || settings[0] == "tolk_array" {
		if err := storeArrayTag(builder, fieldVal, parseType, settings[1:], settings[0] == "tolk_array"); err != nil {
			return fmt.Errorf("failed to store array for %s, err: %w", structField.Name, err)
		}
	} else if parseType == reflect.TypeOf(Magic{}) {
		magic := cachedMagic(settings[0])
		if err := builder.StoreUInt(magic.value, magic.bits); err != nil {
			return fmt.Errorf("failed to store magic: %w", err)
		}
	} else if settings[0] == "dict" {
		var dict *cell.Dictionary

		settings = settings[1:]

		isInline := len(settings) > 0 && settings[0] == "inline"
		if isInline {
			settings = settings[1:]
		}

		if len(settings) < 3 || settings[1] != "->" {
			dict = fieldVal.Interface().(*cell.Dictionary)
		} else {
			var err error
			dict, err = prepareDict(fieldVal, settings, *structField)
			if err != nil {
				return fmt.Errorf("failed to prepare dict for %s, err: %w", structField.Name, err)
			}
		}

		if isInline {
			dCell, err := dict.ToCell()
			if err != nil {
				return fmt.Errorf("failed to serialize inline dict to cell for %s, err: %w", structField.Name, err)
			}

			if dCell == nil {
				// TLB Hashmap (non-E) has no empty representation: hm_edge always
				// carries a node, only HashmapE has hme_empty. An empty dict simply
				// cannot be serialized inline.
				return fmt.Errorf("inline dict in field %s cannot be empty: TLB Hashmap (non-E) has no empty representation, use non-inline 'dict N' (HashmapE) if the dict can be empty", structField.Name)
			}

			if err = builder.StoreBuilder(dCell.ToBuilder()); err != nil {
				return fmt.Errorf("failed to store inline dict for %s, err: %w", structField.Name, err)
			}
		} else {
			if err := builder.StoreDict(dict); err != nil {
				return fmt.Errorf("failed to store dict for %s, err: %w", structField.Name, err)
			}
		}
	} else if settings[0] == "var" {
		sz, err := strconv.Atoi(settings[2])
		if err != nil {
			panic(err.Error())
		}

		if settings[1] == "uint" {
			err = builder.StoreBigVarUInt(fieldVal.Interface().(*big.Int), uint(sz))
			if err != nil {
				return fmt.Errorf("failed to store var uint: %w", err)
			}
		} else if settings[1] == "int" {
			err = builder.StoreBigVarInt(fieldVal.Interface().(*big.Int), uint(sz))
			if err != nil {
				return fmt.Errorf("failed to store var int: %w", err)
			}
		} else {
			panic("var of type " + settings[1] + " is not supported")
		}
	} else {
		panic(fmt.Sprintf("cannot serialize field '%s' as tag '%s', use manual serialization", structField.Name, structField.Tag.Get("tlb")))
	}

	if asRef {
		err := root.StoreRef(builder.EndCell())
		if err != nil {
			return fmt.Errorf("failed to store cell to ref for %s, err: %w", structField.Name, err)
		}
	}

	return nil
}

var cellType = reflect.TypeOf(&cell.Cell{})
var coinsType = reflect.TypeFor[Coins]()

func checkStringTagType(typ reflect.Type) error {
	if typ.Kind() == reflect.String {
		return nil
	}
	if typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.Uint8 {
		return nil
	}
	return fmt.Errorf("string tag supports only string or []byte, got %s", typ.String())
}

func loadStringTagValue(typ reflect.Type, loader *cell.Slice) (reflect.Value, error) {
	if typ.Kind() == reflect.String {
		str, err := loader.LoadStringSnake()
		if err != nil {
			return reflect.Value{}, err
		}
		return reflect.ValueOf(str), nil
	}

	data, err := loader.LoadBinarySnake()
	if err != nil {
		return reflect.Value{}, err
	}
	return reflect.ValueOf(data), nil
}

func stringTagToCell(fieldVal reflect.Value, typ reflect.Type) (*cell.Cell, error) {
	if err := checkStringTagType(typ); err != nil {
		return nil, err
	}

	builder := cell.BeginCell()
	if typ.Kind() == reflect.String {
		if err := builder.StoreStringSnake(fieldVal.String()); err != nil {
			return nil, err
		}
	} else {
		if err := builder.StoreBinarySnake(fieldVal.Bytes()); err != nil {
			return nil, err
		}
	}

	return builder.EndCell(), nil
}

func checkAddressTag(addr *address.Address, settings []string) error {
	std, ext, required := false, false, false
	for i := 1; i < len(settings); i++ {
		switch settings[i] {
		case "std":
			std = true
		case "ext":
			ext = true
		case "required":
			required = true
		case "":
		default:
			panic("unknown address tag option: " + settings[i])
		}
	}

	if std && ext {
		return fmt.Errorf("address cannot be both std and ext")
	}

	if addr == nil || addr.IsAddrNone() {
		if required {
			return fmt.Errorf("address is required")
		}
		return nil
	}

	if std && addr.Type() != address.StdAddress {
		return fmt.Errorf("address should be std, got type %d", addr.Type())
	}
	if ext && addr.Type() != address.ExtAddress {
		return fmt.Errorf("address should be ext, got type %d", addr.Type())
	}

	return nil
}

func structLoad(field reflect.Type, loader *cell.Slice, skipMagic, skipProofBranches bool, budget *cell.DictWalkBudget) (reflect.Value, error) {
	if cellType == field {
		c, err := loader.ToCell()
		if err != nil {
			return reflect.Value{}, fmt.Errorf("failed to convert slice to cell: %w", err)
		}
		return reflect.ValueOf(c), nil
	}

	newTyp := field
	if newTyp.Kind() == reflect.Ptr {
		newTyp = newTyp.Elem()
	}

	nVal := reflect.New(newTyp)

	err := loadFromCell(nVal.Interface(), loader, skipProofBranches, skipMagic, budget)
	if err != nil {
		return reflect.Value{}, fmt.Errorf("failed to load from cell for %s, err: %w", field.Name(), err)
	}

	if field.Kind() != reflect.Ptr {
		nVal = nVal.Elem()
	}

	return nVal, nil
}

func structStore(field reflect.Value, name string) (*cell.Cell, error) {
	if field.Type() == cellType {
		if field.IsNil() {
			return cell.BeginCell().EndCell(), nil
		}
		return field.Interface().(*cell.Cell), nil
	}

	inf := field.Interface()

	c, err := ToCell(inf)
	if err != nil {
		return nil, fmt.Errorf("failed to store to cell for %s of type %s, err: %w", name, field.Type().String(), err)
	}
	return c, nil
}
