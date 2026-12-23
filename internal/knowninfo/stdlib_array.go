package knowninfo

import (
	"crypto/sha256"
	"encoding/hex"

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
	noptr := k.runtime.md.NoPtrData()
	budget := uint64(64 << 10)
	checks := 16
	var owner *entity.Function
	var ref disasm.PossibleStr
	for fn := range pkg.Functions {
		if !isPackageInit(fn) {
			continue
		}
		code := k.initSliceCode(fn, &budget)
		disasm.StaticAddresses(code, fn.Addr, k.Wrapper.GoArch(), func(addr, pc uint64) {
			if checks <= 0 || !k.sliceBackingFits(noptr, addr, precomputedSize) {
				return
			}
			checks--
			buf, err := k.Wrapper.ReadAddr(addr, precomputedSize)
			if err != nil || len(buf) != precomputedSize {
				return
			}
			sum := sha256.Sum256(buf)
			if hex.EncodeToString(sum[:]) != precomputedSHA256 {
				return
			}
			if owner != nil && (owner != fn || ref.Addr != addr) {
				checks = 0
				return
			}
			owner = fn
			ref = disasm.PossibleStr{Addr: addr, Size: precomputedSize, PC: pc, Array: true}
		})
	}
	if owner != nil && budget > 0 && checks > 0 {
		consume(owner, []disasm.PossibleStr{ref})
	}
}
