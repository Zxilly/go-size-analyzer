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
