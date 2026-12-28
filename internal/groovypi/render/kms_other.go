//go:build !linux

package render

import "errors"

// OpenKMS needs Linux.
func OpenKMS(KMSOptions) (Renderer, error) {
	return nil, errors.New("render: KMS output needs Linux")
}
