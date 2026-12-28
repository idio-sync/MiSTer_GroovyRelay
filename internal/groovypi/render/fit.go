package render

// Fit places a source field of any size into dst, a Width x 240 field (the
// field height of both presets). Per axis, a smaller source is centred on black
// and a larger one is cropped equally on both sides. Nothing is scaled. Both
// buffers are B, G, R. A src too short for its stated size gives a black field.
func Fit(dst []byte, src []byte, srcW, srcH int) {
	dstH := Preset480i.FieldHeight()
	dst = dst[:rowBytes*dstH]
	if srcW <= 0 || srcH <= 0 || len(src) < srcW*srcH*bytesPerPixel {
		clear(dst)
		return
	}
	dstX, srcX, w := fitAxis(Width, srcW)
	dstY, srcY, h := fitAxis(dstH, srcH)

	clear(dst[:dstY*rowBytes])
	clear(dst[(dstY+h)*rowBytes:])
	for y := 0; y < h; y++ {
		row := dst[(dstY+y)*rowBytes:][:rowBytes]
		from := src[((srcY+y)*srcW+srcX)*bytesPerPixel:][:w*bytesPerPixel]
		clear(row[:dstX*bytesPerPixel])
		copy(row[dstX*bytesPerPixel:], from)
		clear(row[(dstX+w)*bytesPerPixel:])
	}
}

// fitAxis returns where to start in the destination and source, and how much
// to copy.
func fitAxis(dst, src int) (dstOff, srcOff, n int) {
	if src <= dst {
		return (dst - src) / 2, 0, src
	}
	return 0, (src - dst) / 2, dst
}
