package telephony

import "encoding/binary"

// MuLawSilence is the μ-law code for the silence byte (zero PCM value).
const MuLawSilence = byte(0xFF)

// WalkWAVChunks walks a WAV file's RIFF sub-chunks, starting immediately after
// the 12-byte "RIFF"+size+"WAVE" header, and invokes visit for each chunk found
// (its 4-byte id, the offset of its body, and its declared size). Chunk bodies
// are word-aligned per the RIFF spec — an odd-sized chunk is followed by one pad
// byte before the next chunk header — which this walk accounts for. Iteration
// stops as soon as visit returns false, or the chunk headers run past the end of
// wav.
func WalkWAVChunks(wav []byte, visit func(id string, bodyOffset, size int) (keepGoing bool)) {
	for i := 12; i+8 <= len(wav); {
		id := string(wav[i : i+4])
		sz := int(binary.LittleEndian.Uint32(wav[i+4 : i+8]))
		body := i + 8
		if !visit(id, body, sz) {
			return
		}
		i = body + sz + (sz & 1)
	}
}

// LinearToMuLaw encodes a 16-bit PCM sample to a G.711 μ-law byte.
// Finds the μ-law byte that best represents the input by searching all 256 values.
// Ties resolve in two ordered steps: (1) prefer the larger decoded magnitude;
// (2) the residual ±0 tie resolves to 0xFF.
func LinearToMuLaw(sample int16) byte {
	minErr := int32(32768)
	bestByte := MuLawSilence
	bestMag := int32(0)

	for b := 0; b <= 255; b++ {
		decoded := muLawToLinear(byte(b))
		err := absInt32(int32(sample) - int32(decoded))
		mag := absInt32(int32(decoded))

		// Update best if: (1) this code has strictly lower error, OR
		// (2) same error but larger magnitude, OR
		// (3) same error and same magnitude (zero), prefer 0xFF (larger byte value)
		isBetter := false
		if err < minErr {
			isBetter = true
		} else if err == minErr && mag > bestMag {
			isBetter = true
		} else if err == minErr && mag == bestMag && mag == 0 && byte(b) > bestByte {
			isBetter = true
		}

		if isBetter {
			minErr = err
			bestMag = mag
			bestByte = byte(b)
		}
	}

	return bestByte
}

// muLawToLinear decodes one G.711 μ-law byte to a signed 16-bit PCM sample
// (standard Sun/G.711 reference algorithm; full-scale ≈ ±32124).
func muLawToLinear(u byte) int16 {
	const bias = 0x84
	u = ^u
	sign := u & 0x80
	exponent := (u >> 4) & 0x07
	mantissa := u & 0x0F
	sample := (int(mantissa)<<3 + bias) << exponent
	sample -= bias
	if sign != 0 {
		return int16(-sample)
	}
	return int16(sample)
}

func absInt32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}
