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
		{"above the cap is capped", "1h", maxTraceTimeout, codes.OK},
		{"invalid duration", "soon", 0, codes.InvalidArgument},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			timeout, err := traceTimeout(tc.requested)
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
		{"unlimited gets the cap", 0, int(maxTraceLimit)},
		{"below the cap is kept", 1024, 1024},
		{"at the cap is kept", maxTraceLimit, int(maxTraceLimit)},
		{"above the cap is capped", maxTraceLimit + 1, int(maxTraceLimit)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, traceOutputLimit(tc.requested))
		})
	}
}
