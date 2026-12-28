//go:build !linux || !(arm64 || amd64)

package audio

import "errors"

// OpenALSA is only available on 64-bit Linux.
func OpenALSA(device string, rate, channels int) (Output, error) {
	return nil, errors.New("audio output requires 64-bit Linux")
}
