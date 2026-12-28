package dwarf

import (
	"debug/dwarf"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// Traverse statically typed aggregates and initialized, file-backed pointers.
// These are references from a variable, not declarations of the target objects.
// Interfaces are resolved later when the runtime types and itabs are available.
type typedDataWalker struct {
	memory     MemoryReader
	references map[dwarf.Type]bool
	checking   map[dwarf.Type]bool
	truncated  int
	contents   []Content
	visited    int
	err        error
	objects    map[typedObject]bool
	targets    map[typedObject]bool
}

type typedObject struct {
	addr uint64
	typ  dwarf.Type
}

// Go's DW_AT_go_kind distinguishes slices/strings and runtime-managed types
// from user structs. debug/dwarf does not retain this extension on Type.
func ReadGoTypeKinds(d *dwarf.Data) (map[dwarf.Type]int64, error) {
	return scanGoTypeKinds(d, nil)
}

func scanGoTypeKinds(d *dwarf.Data, visit func(*dwarf.Entry)) (map[dwarf.Type]int64, error) {
	if d == nil {
		return nil, errors.New("missing DWARF data")
	}
	kinds := map[dwarf.Type]int64{}
	type kindEntry struct {
		off  dwarf.Offset
		kind int64
	}
	var pending []kindEntry
	// debug/dwarf resolves typedef sizes (and zero-length array fields)
	// inside Data.Type, before we can inspect the returned Go types.
	edges := make(map[dwarf.Offset]dwarf.Offset)
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			break
		}
		if visit != nil {
			visit(e)
		}
		switch e.Tag {
		case dwarf.TagTypedef, dwarf.TagConstType, dwarf.TagVolatileType, dwarf.TagRestrictType, dwarf.TagArrayType:
			if next, ok := e.Val(dwarf.AttrType).(dwarf.Offset); ok {
				edges[e.Offset] = next
			}
		default:
			// Other tags do not add a by-value type edge.
		}
		kind, ok := e.Val(dwarf.Attr(0x2900)).(int64)
		if ok && kind >= 17 && kind <= 26 {
			pending = append(pending, kindEntry{e.Offset, kind})
		}
	}
	for off := range edges {
		for depth := 0; ; depth++ {
			next, ok := edges[off]
			if !ok {
				break
			}
			if depth >= maxTypeDepth {
				return nil, fmt.Errorf("cyclic or too deep DWARF type at %#x", off)
			}
			off = next
		}
	}
	// Record explicit kinds before filling gaps on typedef/qualifier
	// chains. A named alias must not overwrite an explicit underlying kind.
	var aliases []dwarf.Type
	for _, item := range pending {
		t, err := d.Type(item.off)
		if err != nil || t == nil {
			continue
		}
		kinds[t] = item.kind
		switch t.(type) {
		case *dwarf.TypedefType, *dwarf.QualType:
			aliases = append(aliases, t)
		default:
			// Only aliases need kind propagation.
		}
	}
	for _, t := range aliases {
		kind := kinds[t]
		for range maxTypeDepth {
			switch v := t.(type) {
			case *dwarf.TypedefType:
				t = v.Type
			case *dwarf.QualType:
				t = v.Type
			default:
				t = nil
			}
			if t == nil {
				break
			}
			if _, ok := kinds[t]; ok {
				break
			}
			kinds[t] = kind
		}
	}
	return kinds, nil
}

func (w *typedDataWalker) isString(t *dwarf.StructType) bool {
	return t.StructName == "string" || w.memory.Kinds[t] == 24
}

func (w *typedDataWalker) isSlice(t *dwarf.StructType) bool {
	return strings.HasPrefix(t.StructName, "[]") || w.memory.Kinds[t] == 23
}

func underlying(t dwarf.Type) dwarf.Type {
	for range maxTypeDepth {
		switch v := t.(type) {
		case *dwarf.TypedefType:
			t = v.Type
		case *dwarf.QualType:
			t = v.Type
		default:
			return t
		}
	}
	return nil
}

func (w *typedDataWalker) hasReferences(t dwarf.Type, depth int) bool {
	if t == nil || depth >= maxTypeDepth {
		w.truncated++
		return false
	}
	if value, ok := w.references[t]; ok {
		return value
	}
	if w.runtimeManaged(t) {
		return w.isInterfaceSlot(t)
	}
	// An in-progress or depth-limited branch cannot prove absence of
	// references. Only cache a negative result from a complete search.
	if w.checking == nil {
		w.checking = map[dwarf.Type]bool{}
	}
	if w.checking[t] {
		w.truncated++
		return false
	}
	w.checking[t] = true
	defer delete(w.checking, t)
	before := w.truncated
	result := false
	switch typ := underlying(t).(type) {
	case *dwarf.PtrType:
		result = w.pointerTarget(typ) != nil
	case *dwarf.StructType:
		if typ.Incomplete || typ.Kind == "union" {
			return false
		}
		header := w.isString(typ) || typ.StructName == "embed.FS" || w.isSlice(typ)
		result = header
		missing := -1
		for i, field := range typ.Field {
			if field == nil || field.Type == nil {
				missing = i
				continue
			}
			result = result || w.hasReferences(field.Type, depth+1)
		}
		if missing >= 0 && depth == 0 && (header || !result) {
			w.err = fmt.Errorf("field %d has no type", missing)
			return false
		}
	case *dwarf.ArrayType:
		result = w.hasReferences(typ.Type, depth+1)
	default:
	}
	if result || w.truncated == before {
		w.references[t] = result
	}
	return result
}

func (w *typedDataWalker) isInterfaceSlot(t dwarf.Type) bool {
	width := w.memory.InterfaceWord
	if width != 4 && width != 8 {
		return false
	}
	typ, ok := underlying(t).(*dwarf.StructType)
	if !ok || typ.Incomplete || typ.Kind == "union" || typ.ByteSize != int64(2*width) {
		return false
	}
	return w.memory.Kinds[t] == 20 || w.memory.Kinds[typ] == 20 ||
		typ.StructName == "runtime.iface" || typ.StructName == "runtime.eface"
}

func (w *typedDataWalker) runtimeManaged(t dwarf.Type) bool {
	for _, kind := range []int64{w.memory.Kinds[t], w.memory.Kinds[underlying(t)]} {
		switch kind {
		case 18, 19, 20, 21, 26: // chan, func, interface, map, unsafe.Pointer
			return true
		}
	}
	if typ, ok := underlying(t).(*dwarf.StructType); ok {
		return typ.StructName == "runtime.eface" || typ.StructName == "runtime.iface"
	}
	return false
}

func (w *typedDataWalker) pointerTarget(t *dwarf.PtrType) dwarf.Type {
	if t == nil || t.Type == nil || (t.ByteSize != 4 && t.ByteSize != 8) || w.runtimeManaged(t.Type) {
		return nil
	}
	target := underlying(t.Type)
	switch target.(type) {
	case nil, *dwarf.VoidType, *dwarf.FuncType, *dwarf.UnspecifiedType:
		return nil
	}
	if aggregate, ok := target.(*dwarf.StructType); ok && (aggregate.Incomplete || aggregate.Kind == "union") {
		return nil
	}
	if size, ok := checkedTypeSize(target, 0); !ok || size <= 0 {
		return nil
	}
	return target
}

func (w *typedDataWalker) pointer(t *dwarf.PtrType, addr uint64, prefix string, depth int) {
	target := w.pointerTarget(t)
	if target == nil {
		return
	}
	data, err := w.memory.readExact(addr, uint64(t.ByteSize))
	if err != nil {
		return
	} // BSS and unavailable static pointer fields add no evidence.
	pointer, err := readUintTo64(data, w.memory.ByteOrder)
	if err != nil || pointer == 0 {
		return
	}
	resolved := w.memory.resolve(pointer, addr)
	key := typedObject{addr: resolved, typ: target}
	if w.objects[key] || w.targets[key] {
		return
	}
	checkpoint := len(w.contents)
	size, ok := checkedTypeSize(target, 0)
	if !ok || !w.add(prefix, "*", resolved, uint64(size)) {
		return
	}
	if w.targets == nil {
		w.targets = make(map[typedObject]bool)
	}
	w.targets[key] = true
	w.walk(target, resolved, joinContent(prefix, "*"), depth+1)
	if w.err != nil {
		// A newly followed pointer must not discard a variable's other valid
		// fields when its target contains an invalid or unsupported header.
		w.contents = w.contents[:checkpoint]
		w.err = nil
	}
}

func joinContent(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func (w *typedDataWalker) add(prefix, name string, addr, size uint64) bool {
	if size == 0 || addr == 0 {
		return false
	}
	if size > ^uint64(0)-addr || (w.memory.Limit != 0 && size > w.memory.Limit) {
		return false
	}
	if w.memory.Valid != nil {
		if !w.memory.Valid(addr, size) {
			return false
		}
	} else if _, err := w.memory.readExact(addr, size); err != nil {
		return false
	}
	w.contents = append(w.contents, Content{Name: joinContent(prefix, name), Addr: addr, Size: size})
	return true
}

func (w *typedDataWalker) walk(t dwarf.Type, addr uint64, prefix string, depth int) {
	if w.err != nil || depth >= maxTypeDepth || w.visited >= 8192 {
		return
	}
	if !w.hasReferences(t, 0) || w.err != nil {
		return
	}
	key := typedObject{addr: addr, typ: underlying(t)}
	if w.objects == nil {
		w.objects = make(map[typedObject]bool)
	}
	if w.objects[key] {
		return
	}
	w.objects[key] = true
	w.visited++
	switch typ := underlying(t).(type) {
	case *dwarf.PtrType:
		w.pointer(typ, addr, prefix, depth)
	case *dwarf.StructType:
		switch {
		case w.isInterfaceSlot(t):
			w.contents = append(w.contents, Content{Addr: addr, Size: uint64(typ.ByteSize), InterfaceSlot: true})
		case w.isString(typ):
			pointer, size, err := readString(typ, addr, w.memory)
			if err != nil {
				w.err = err
				return
			}
			w.add(prefix, "string", pointer, size)
		case typ.StructName == "embed.FS":
			parts, err := readEmbedFS(typ, addr, w.memory)
			if err != nil {
				w.err = err
				return
			}
			for _, part := range parts {
				w.add(prefix, part.Name, part.Addr, part.Size)
			}
		case w.isSlice(typ):
			w.slice(typ, addr, prefix, depth)
		default:
			for _, field := range typ.Field {
				if field == nil || field.ByteOffset < 0 || field.BitSize != 0 || field.ByteOffset > typ.ByteSize || uint64(field.ByteOffset) > ^uint64(0)-addr {
					continue
				}
				size, ok := checkedTypeSize(field.Type, 0)
				if !ok || size > typ.ByteSize-field.ByteOffset {
					continue
				}
				w.walkChild(field.Type, addr+uint64(field.ByteOffset), joinContent(prefix, field.Name), depth+1)
			}
		}
	case *dwarf.ArrayType:
		size, ok := checkedTypeSize(typ, 0)
		if !ok || size <= 0 || uint64(size) > ^uint64(0)-addr {
			return
		}
		stride := uint64(size / typ.Count)
		if typ.StrideBitSize != 0 && (stride > math.MaxInt64/8 || typ.StrideBitSize != int64(stride*8)) {
			return
		}
		for i := int64(0); i < min(typ.Count, 8192) && w.visited < 8192; i++ {
			w.walkChild(typ.Type, addr+uint64(i)*stride, fmt.Sprintf("%s[%d]", prefix, i), depth+1)
		}
	default:
	}
}

// A malformed nested header invalidates that field alone.
func (w *typedDataWalker) walkChild(t dwarf.Type, addr uint64, prefix string, depth int) {
	w.walk(t, addr, prefix, depth)
	w.err = nil
}

func (w *typedDataWalker) slice(t *dwarf.StructType, addr uint64, prefix string, depth int) {
	if t == nil || len(t.Field) != 3 || t.Field[0] == nil || t.Field[0].Type == nil {
		w.err = errors.New("slice header has no array field")
		return
	}
	if err := checkHeader(t, fieldPattern{"array", safeTypeString(t.Field[0].Type)}, fieldPattern{"len", "int"}, fieldPattern{"cap", "int"}); err != nil {
		w.err = err
		return
	}
	array, ok := underlying(t.Field[0].Type).(*dwarf.PtrType)
	if !ok || array.Type == nil {
		w.err = errors.New("slice array field has no valid element type")
		return
	}
	elemSize, ok := checkedTypeSize(array.Type, 0)
	if !ok || elemSize == 0 {
		return
	}
	values, err := readHeader(t, addr, w.memory)
	if errors.Is(err, wrapper.ErrAddrNotFound) {
		return
	}
	if err != nil {
		w.err = err
		return
	}
	length, err := signedLength(values[1], array.ByteSize)
	if err != nil {
		w.err = err
		return
	}
	capacity, err := signedLength(values[2], array.ByteSize)
	if err != nil {
		w.err = err
		return
	}
	stride := uint64(elemSize)
	if capacity < length || capacity > ^uint64(0)/stride {
		w.err = errors.New("invalid slice length or capacity")
		return
	}
	base := w.memory.resolve(values[0], addr)
	if !w.add(prefix, "[]"+safeTypeString(array.Type), base, capacity*stride) || !w.hasReferences(array.Type, 0) {
		return
	}
	for i := uint64(0); i < min(length, 8192) && w.visited < 8192; i++ {
		w.walkChild(array.Type, base+i*stride, fmt.Sprintf("%s[%d]", prefix, i), depth+1)
	}
}
