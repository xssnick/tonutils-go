package tl

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"reflect"
	"strings"
	"sync"
)

type Serializable interface{}
type Raw []byte

type ParseableTL interface {
	Parse(data []byte) ([]byte, error)
}

type SerializableTL interface {
	Serialize(buf *bytes.Buffer) error
}

type TL interface {
	ParseableTL
	SerializableTL
}

var _SchemaIDByTypeName = map[string]uint32{}
var _SchemaIDByName = map[string]uint32{}
var _SchemaByID = map[uint32]*structInfo{}

var _BoolTrueID = CRC("boolTrue = Bool")
var _BoolFalseID = CRC("boolFalse = Bool")

var _BoolTrue = func() []byte {
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, _BoolTrueID)
	return buf
}()

var _BoolFalse = func() []byte {
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, _BoolFalseID)
	return buf
}()

// AppendBool appends the canonical boxed TL Bool value to dst.
func AppendBool(dst []byte, value bool) []byte {
	if value {
		return append(dst, _BoolTrue...)
	}

	return append(dst, _BoolFalse...)
}

var Logger = func(a ...any) {}

var DefaultSerializeBufferSize = 1024

func parseAllowed(leftTags []string) []string {
	if len(leftTags) == 0 {
		return nil
	}

	allowed := strings.Join(leftTags, "")
	if !strings.HasPrefix(allowed, "[") || !strings.HasSuffix(allowed, "]") {
		panic("corrupted allowed list tag, should be [a,b,c], got " + allowed)
	}

	// cut brackets
	allowed = allowed[1 : len(allowed)-1]
	list := strings.Split(allowed, ",")

	var finalList = make([]string, 0, len(list))
	for _, s := range list {
		if vals, ok := _allowedGroup[s]; ok {
			// short group alias for many types
			finalList = append(finalList, vals...)
		} else {
			finalList = append(finalList, s)
		}
	}

	return finalList
}

var _allowedGroup = map[string][]string{}
var _structInfoTable = map[string]*structInfo{}
var _structInfoTableByType = map[reflect.Type]*structInfo{}
var _structInfoTableTLNames = map[string]*structInfo{}

type unregisteredTL struct{}

func finalizeStructInfoReference(si *structInfo, refreshAll bool) {
	si.finalized = true

	if len(si.tlName) > 0 {
		siCached := _structInfoTableTLNames[si.tlName]
		if siCached != nil {
			refreshAll = true
			if siCached.finalized {
				Logger("TL struct names conflict: " + si.tp.String() + " and " + siCached.tp.String() + " (" + si.tlName + ")")
			}
			*siCached = *si
		} else {
			_structInfoTableTLNames[si.tlName] = si
		}

		_SchemaByID[binary.LittleEndian.Uint32(si.id)] = si
	}

	siType := _structInfoTable[si.tp.String()]
	if siType == nil {
		_structInfoTable[si.tp.String()] = si
	} else if siType != si {
		refreshAll = true
		*siType = *si
	}

	siTypeByType := _structInfoTableByType[si.tp]
	if siTypeByType == nil {
		_structInfoTableByType[si.tp] = si
	} else if siTypeByType != si {
		refreshAll = true
		*siTypeByType = *si
	}

	if refreshAll {
		precomputeMinimumWireSizes(nil)
	} else {
		precomputeMinimumWireSizes(si)
	}
}

func getStructInfoReference(t reflect.Type) *structInfo {
	if t.Kind() != reflect.Struct {
		panic("tl type kind should be a struct, not a pointer or something else")
	}

	if t == reflect.TypeOf(Raw{}) {
		return rawStructInfo
	}

	si := _structInfoTableByType[t]
	if si == nil {
		si = &structInfo{tp: reflect.TypeOf(unregisteredTL{})}
		_structInfoTableByType[t] = si
		_structInfoTable[t.String()] = si
	}
	return si
}

func getStructInfoReferenceByShortName(name string) *structInfo {
	si := _structInfoTableTLNames[name]
	if si == nil {
		si = &structInfo{tp: reflect.TypeOf(unregisteredTL{})}
		_structInfoTableTLNames[name] = si
	}
	return si
}

// RegisterAllowedGroup - register an alias for a group of types to use in tl tags in [brackets]
// In case the name is already registered, types will be appended
func RegisterAllowedGroup(name string, names ...string) {
	initMx.Lock() // we lock because init() methods in independent packages can be called in parallel
	defer initMx.Unlock()

	grp := _allowedGroup[name]
	grp = append(grp, names...)
	_allowedGroup[name] = grp
}

func Register(typ any, tl string) uint32 {
	t := reflect.TypeOf(typ)
	return RegisterWithFabric(typ, tl, func() reflect.Value {
		return reflect.New(t)
	})
}

var initMx sync.Mutex

func RegisterWithFabric(typ any, tl string, fab func() reflect.Value) uint32 {
	initMx.Lock() // we lock because init() methods in independent packages can be called in parallel
	defer initMx.Unlock()

	t := reflect.TypeOf(typ)

	// A pre-existing placeholder may already participate in the cached
	// sizes of any number of registered parents.
	refreshAll := _structInfoTableByType[t] != nil
	si := getStructInfoReference(t)
	if si.finalized {
		panic(fmt.Errorf("tl object has already been registered with type %s", t.String()))
	}

	var id uint32
	if len(tl) > 0 {
		name := strings.SplitN(tl, " ", 2)[0]
		nameParts := strings.SplitN(name, "#", 2)

		if len(nameParts) > 1 {
			b, err := hex.DecodeString(nameParts[1])
			if err != nil {
				panic("invalid predefined id for " + name + ": " + err.Error())
			}
			id = binary.BigEndian.Uint32(b)
		} else {
			id = CRC(tl)
		}
		_SchemaIDByName[nameParts[0]] = id
		_SchemaIDByTypeName[t.String()] = id

		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, id)

		si.id = b
		si.idNum = id
		si.tlName = nameParts[0]
	}
	si.tp = t
	si.fabric = fab

	nw := fab().Interface()

	// if we have custom method, we use it
	if _, ok := nw.(SerializableTL); ok {
		si.manualSerialize = true
	}
	if _, ok := nw.(ParseableTL); ok {
		si.manualParse = true
	}

	if !si.manualSerialize || !si.manualParse {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)

			tag := strings.TrimSpace(f.Tag.Get("tl"))
			if len(tag) == 0 {
				panic("every TL struct field must have `tl` tag, if you want to skip field use tag `-`")
			}

			if tag == "-" {
				continue
			}
			tags := strings.Split(tag, " ")

			if cf := compileField(t, f, tags); cf != nil {
				si.fields = append(si.fields, cf)
			}
		}
	}

	finalizeStructInfoReference(si, refreshAll)

	if len(tl) > 0 {
		Logger("TL Registered:", hex.EncodeToString(si.id), tl)
	} else {
		Logger("TL Registered without id:", si.tp.String())
	}
	return id
}

var ieeeTable = crc32.MakeTable(crc32.IEEE)

func CRC(schema string) uint32 {
	schema = strings.ReplaceAll(schema, "(", "")
	schema = strings.ReplaceAll(schema, ")", "")
	return crc32.Checksum([]byte(schema), ieeeTable)
}

const maxPooledHashBufferSize = 64 << 10

type hashSerializeBuffer struct {
	data []byte
}

var hashSerializeBufferPool = sync.Pool{
	New: func() any {
		return &hashSerializeBuffer{}
	},
}

func Hash(key any) ([]byte, error) {
	if raw, ok := key.(Raw); ok {
		hash := sha256.Sum256(raw)
		return hash[:], nil
	}

	capacity := initialSerializeCapacity(key, true)
	buffer := hashSerializeBufferPool.Get().(*hashSerializeBuffer)
	if capacity < 0 || cap(buffer.data) < capacity {
		buffer.data = make([]byte, 0, capacity)
	} else {
		buffer.data = buffer.data[:0]
	}

	data, err := Append(buffer.data, key, true)
	if err != nil {
		releaseHashSerializeBuffer(buffer, buffer.data)
		return nil, fmt.Errorf("key serialize err: %w", err)
	}

	hash := sha256.Sum256(data)
	releaseHashSerializeBuffer(buffer, data)
	return hash[:], nil
}

func releaseHashSerializeBuffer(buffer *hashSerializeBuffer, data []byte) {
	if cap(data) <= maxPooledHashBufferSize {
		buffer.data = data[:0]
	} else {
		buffer.data = nil
	}
	hashSerializeBufferPool.Put(buffer)
}
