package keeper

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTraceTimeout(t *testing.T) {
	testCases := []struct {
		name      string
		requested string
		expected  time.Duration
		expCode   codes.Code
	}{
		{"unset uses the default", "", defaultTraceTimeout, codes.OK},
		{"below the cap is kept", "10s", 10 * time.Second, codes.OK},
		{"above the cap is capped", "1h", 30 * time.Second, codes.OK},
		{"invalid duration", "soon", 0, codes.InvalidArgument},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			timeout, err := traceCaps{timeout: 30 * time.Second}.parseTimeout(tc.requested)
			require.Equal(t, tc.expCode, status.Code(err))
			require.Equal(t, tc.expected, timeout)
		})
	}
}

func TestTraceOutputLimit(t *testing.T) {
	testCases := []struct {
		name      string
		requested int32
		expected  int
	}{
		{"unlimited gets the cap", 0, 4096},
		{"below the cap is kept", 1024, 1024},
		{"at the cap is kept", 4096, 4096},
		{"above the cap is capped", 4097, 4096},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, traceCaps{limit: 4096}.outputLimit(tc.requested))
		})
	}
}
