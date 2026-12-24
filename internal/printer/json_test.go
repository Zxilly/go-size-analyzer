//go:build !js && !wasm

package printer

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONIndentBounds(t *testing.T) {
	var out bytes.Buffer
	for _, n := range []int{-1, MaxJSONIndent + 1, math.MaxInt} {
		require.ErrorContains(t, JSON([]int{1}, &out, &JSONOption{Indent: &n}), "--indent")
		require.Empty(t, out.String())
	}
	require.NoError(t, ValidateJSONIndent(nil))
	for _, n := range []int{0, MaxJSONIndent} {
		out.Reset()
		require.NoError(t, JSON([]int{1}, &out, &JSONOption{Indent: &n}))
		require.JSONEq(t, "[1]", out.String())
	}
}
