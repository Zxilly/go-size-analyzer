package knowninfo

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// The nistec initializer stores a pointer into BSS. No length survives there,
// and the linker can discard every indexed use while retaining the array.
// Match the entire byte literal in crypto/internal/fips140/nistec/p256_table.go
// (Go 1.25 through 1.28 devel). A changed table needs independent verification.
const (
	nistecPackage     = "crypto/internal/fips140/nistec"
	precomputedSize   = 88064
	precomputedSHA256 = "a3a5d08c40939adb7c0e9e4f5b689721296130750ab4e38fe4543294c8dbbfe3"
)

func (k *KnownInfo) collectStdlibArray(consume func(*entity.Function, []disasm.PossibleStr)) {
	pkg, ok := k.Deps.GetPackage(nistecPackage)
	if !ok || pkg.Name != nistecPackage || k.runtime.md == nil {
		return
	}
	if owner, ref := k.findStdlibArray(pkg, precomputedSHA256); owner != nil {
		consume(owner, []disasm.PossibleStr{ref})
	}
}

func (k *KnownInfo) findStdlibArray(pkg *entity.Package, digest string) (*entity.Function, disasm.PossibleStr) {
	noptr := k.runtime.md.NoPtrData()
	budget := uint64(64 << 10)
	checks := 16
	conflict := false
	var owner *entity.Function
	var ref disasm.PossibleStr
	for _, fn := range slices.SortedFunc(pkg.Functions, compareFunctionAddress) {
		if !isPackageInit(fn) {
			continue
		}
		code := k.initSliceCode(fn, &budget)
		disasm.StaticAddresses(code, fn.Addr, k.Wrapper.GoArch(), func(addr, pc uint64) {
			if conflict || checks <= 0 || !k.sliceBackingFits(noptr, addr, precomputedSize) {
				return
			}
			checks--
			buf, err := k.Wrapper.ReadAddr(addr, precomputedSize)
			if err != nil || len(buf) != precomputedSize {
				return
			}
			sum := sha256.Sum256(buf)
			if hex.EncodeToString(sum[:]) != digest {
				return
			}
			if owner != nil && (owner != fn || ref.Addr != addr) {
				conflict = true
				return
			}
			owner = fn
			ref = disasm.PossibleStr{Addr: addr, Size: precomputedSize, PC: pc, Array: true}
		})
	}
	if budget == 0 || conflict {
		return nil, disasm.PossibleStr{}
	}
	return owner, ref
}
