package knowninfo

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestInterfaceSlotLimitIgnoresArrivalOrder(t *testing.T) {
	var k KnownInfo
	for i := range 100 {
		p := &entity.Package{Name: fmt.Sprintf("p%02d", 99-i)}
		k.recordInterfaceSlot(1, p)
		k.recordInterfaceSlot(1, p)
		k.recordInterfaceSlot(2, &entity.Package{Name: fmt.Sprintf("p%02d", i)})
	}
	require.Len(t, k.interfaceSlots[1], 64)
	require.Equal(t, k.interfaceSlots[2], k.interfaceSlots[1])
	require.Equal(t, "p63", k.interfaceSlots[1][63].Name)
}

func TestInterfaceAddressLimitIgnoresArrivalOrder(t *testing.T) {
	const n = maxInterfaceSlots + 257
	const symbol = (n + 1) * 16
	const load = (n + 2) * 16
	owner := &entity.Package{Name: "declared"}
	other := &entity.Package{Name: "user"}
	for _, step := range []uint64{1, n - 1, n / 2} {
		k := KnownInfo{KnownAddr: entity.NewKnownAddr(nil)}
		for i := range uint64(n) {
			addr := (i*step%n + 1) * 16
			k.recordInterfaceSlot(addr, owner)
		}
		require.Len(t, k.interfaceSlots, maxInterfaceSlots)
		for slot := range k.interfaceSlots {
			if slot > maxInterfaceSlots*16 {
				t.Fatalf("step %d retained slot %#x", step, slot)
			}
		}
		require.Len(t, k.interfaceSlotHeap, maxInterfaceSlots)
		k.interfaceTargets = []interfaceTarget{{slot: 16}, {slot: symbol}, {slot: load}}
		k.KnownAddr.SymbolAddrSpace[symbol] = &entity.Addr{AddrPos: &entity.AddrPos{Addr: symbol, Size: 16}, Pkg: owner, SourceType: entity.AddrSourceSymbol, Boundary: "symbol"}
		k.matchInterfaceSlots(8)
		k.recordInterfaceSlot(load, other)
		require.Nil(t, k.interfaceSlotHeap)
		require.Equal(t, map[uint64][]*entity.Package{16: {owner}, symbol: {owner}, load: {other}}, k.interfaceSlots)
	}
}
