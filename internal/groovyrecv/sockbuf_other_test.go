//go:build !linux

package groovyrecv

import (
	"errors"
	"testing"
)

// macOS refuses a size above its limit and leaves the small default in place.
func TestLargestBuffer(t *testing.T) {
	refused := errors.New("no buffer space")
	for _, tc := range []struct{ limit, want int }{
		{8 << 20, 8 << 20}, {5 << 20, 4 << 20}, {1 << 20, 1 << 20}, {0, 0},
	} {
		set := 0
		got, err := largestBuffer(8<<20, func(n int) error {
			if n > tc.limit {
				return refused
			}
			set = n
			return nil
		})
		if got != tc.want || set != tc.want || (err != nil) != (tc.want == 0) {
			t.Errorf("limit %d: %d, %v (set %d), want %d", tc.limit, got, err, set, tc.want)
		}
	}
}
