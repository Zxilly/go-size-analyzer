package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScalarLookup(t *testing.T) {
	// A Go 1.27 switch returning a different int for each of 35 cases.
	for _, test := range []struct {
		arch, body string
		pc, addr   uint64
		corrupt    []int
	}{
		{"amd64", "4883f822770c488d0d13260800488b04c1c348c7c0ffffffffc3", 0x598cc0, 6402784, []int{4, 5, 8, 16, 17}},
		{"arm64", "1f8800f1a8000054610300d021402991207860f8c0035fd6", 0x17c9e0, 2009680, []int{0, 4, 8, 16, 20}},
	} {
		t.Run(test.arch, func(t *testing.T) {
			code, err := hex.DecodeString(test.body)
			require.NoError(t, err)
			if test.arch == "arm64" {
				code = append(code, 0, 0, 0x80, 0x92)
			}
			ref, ok := ScalarLookup(code, test.pc, test.arch)
			require.True(t, ok)
			require.Equal(t, PossibleStr{Array: true, Addr: test.addr, Size: 35 * 8}, ref)
			for _, i := range test.corrupt {
				bad := append([]byte(nil), code...)
				if test.arch == "arm64" && i == 16 {
					bad[i] ^= 32
				} else {
					bad[i] ^= 1
				}
				_, ok = ScalarLookup(bad, test.pc, test.arch)
				require.False(t, ok, "corruption at %d", i)
			}
			for n := 0; n < 18; n++ {
				_, ok = ScalarLookup(code[:n], test.pc, test.arch)
				require.False(t, ok)
			}
		})
	}
}
