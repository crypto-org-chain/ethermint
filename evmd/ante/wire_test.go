package ante_test

import (
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
)

type txEdit func([]byte) []byte

// rawFields returns the encoding, tag included, of each field in bz. It panics on malformed input.
func rawFields(bz []byte) [][]byte {
	var fields [][]byte
	for len(bz) > 0 {
		_, _, n := protowire.ConsumeField(bz)
		fields = append(fields, bz[:n])
		bz = bz[n:]
	}
	return fields
}

func payload(field []byte) []byte {
	_, _, tagLen := protowire.ConsumeTag(field)
	val, _ := protowire.ConsumeBytes(field[tagLen:])
	return val
}

func bytesField(num protowire.Number, val []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), val)
}

func varintField(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), v)
}

// lengthenVarint re-encodes the varint at the start of bz one byte longer than needed.
func lengthenVarint(bz []byte) []byte {
	_, n := protowire.ConsumeVarint(bz)
	out := slices.Clone(bz[:n])
	out[n-1] |= 0x80
	return append(append(out, 0x00), bz[n:]...)
}

func appendBytes(extra []byte) txEdit {
	return func(bz []byte) []byte { return slices.Concat(bz, extra) }
}

func prependBytes(extra []byte) txEdit {
	return func(bz []byte) []byte { return slices.Concat(extra, bz) }
}

func reverseFields(bz []byte) []byte {
	fields := rawFields(bz)
	slices.Reverse(fields)
	return slices.Concat(fields...)
}

// onField applies fn to the encoding, tag included, of every field num.
func onField(num protowire.Number, fn txEdit) txEdit {
	return func(bz []byte) []byte {
		fields := rawFields(bz)
		for i, field := range fields {
			if got, _, _ := protowire.ConsumeTag(field); got == num {
				fields[i] = fn(field)
			}
		}
		return slices.Concat(fields...)
	}
}

// inField applies fn to the payload of every length-delimited field num.
func inField(num protowire.Number, fn txEdit) txEdit {
	return onField(num, func(field []byte) []byte { return bytesField(num, fn(payload(field))) })
}
