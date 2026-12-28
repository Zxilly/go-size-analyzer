package dwarf

import (
	"debug/dwarf"
	"math"
	"strconv"
)

const maxTypeDepth = 32

// Only by-value edges contribute to layout. A pointer to a recursive
// struct is legal and has a fixed width regardless of its pointee.
func checkedTypeSize(t dwarf.Type, depth int) (int64, bool) {
	const (
		sizeVisiting = -2
		sizeInvalid  = -1
	)
	seen := make(map[dwarf.Type]int64)
	var size func(dwarf.Type, int) (int64, bool, bool)
	size = func(t dwarf.Type, depth int) (int64, bool, bool) {
		if t == nil {
			return 0, false, false
		}
		if n, ok := seen[t]; ok {
			if n == sizeVisiting {
				return 0, false, true
			}
			return n, n >= 0, false
		}
		if depth >= maxTypeDepth {
			if st, ok := t.(*dwarf.StructType); ok && st.ByteSize >= 0 {
				return st.ByteSize, true, false
			}
			return 0, false, false
		}
		seen[t] = sizeVisiting
		n := t.Common().ByteSize
		switch v := t.(type) {
		case *dwarf.TypedefType:
			var ok, cyclic bool
			n, ok, cyclic = size(v.Type, depth+1)
			if cyclic {
				return 0, false, true
			}
			if !ok {
				seen[t] = sizeInvalid
				return 0, false, false
			}
		case *dwarf.QualType:
			var ok, cyclic bool
			n, ok, cyclic = size(v.Type, depth+1)
			if cyclic {
				return 0, false, true
			}
			if !ok {
				seen[t] = sizeInvalid
				return 0, false, false
			}
		case *dwarf.ArrayType:
			elem, ok, cyclic := size(v.Type, depth+1)
			if cyclic {
				return 0, false, true
			}
			if !ok || v.Count < 0 || elem != 0 && v.Count > math.MaxInt64/elem {
				seen[t] = sizeInvalid
				return 0, false, false
			}
			n = v.Count * elem
		case *dwarf.StructType:
			if n < 0 {
				seen[t] = sizeInvalid
				return 0, false, false
			}
			for _, f := range v.Field {
				if f == nil || f.Type == nil {
					continue
				}
				width, ok, cyclic := size(f.Type, depth+1)
				if cyclic {
					return 0, false, true
				}
				if !ok {
					// Keep the struct's own valid ByteSize when a field has an
					// unsized flexible array (Count == -1) or hits the stack
					// depth guard; walk() isolates individual fields.
					continue
				}
				if f.ByteOffset > math.MaxInt64-width {
					seen[t] = sizeInvalid
					return 0, false, false
				}
			}
		default:
			// All other types use the byte size recorded in the DIE.
		}
		if n < 0 {
			seen[t] = sizeInvalid
			return 0, false, false
		}
		seen[t] = n
		return n, true, false
	}
	n, ok, _ := size(t, depth)
	return n, ok
}

// Header checks need Go type names, not recursively expanded definitions
// or function signatures. Keep anonymous and cyclic types bounded too.
func safeTypeString(t dwarf.Type) string {
	seen := make(map[dwarf.Type]bool)
	var prefix string
	for range maxTypeDepth {
		if t == nil || seen[t] {
			return "<invalid>"
		}
		seen[t] = true
		switch v := t.(type) {
		case *dwarf.PtrType:
			prefix += "*"
			t = v.Type
		case *dwarf.QualType:
			prefix += v.Qual + " "
			t = v.Type
		case *dwarf.ArrayType:
			prefix += "[" + strconv.FormatInt(v.Count, 10) + "]"
			t = v.Type
		case *dwarf.StructType:
			return prefix + v.Kind + " " + v.StructName
		case *dwarf.FuncType:
			return prefix + "func"
		case *dwarf.VoidType:
			return prefix + "void"
		default:
			return prefix + t.Common().Name
		}
	}
	return "<invalid>"
}
