package obs

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"iter"
)

// Read only the fields emitted by runtime/pprof that are needed for time
// attribution. CPU, block and mutex all write [count, nanoseconds] for each stack.
func goProfileTimes(data []byte) (map[string]functionTime, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	profile, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var samples, strings [][]byte
	functions := map[uint64]uint64{}
	locations := map[uint64][]uint64{}
	for number, field := range profileFields(profile) {
		switch number {
		case 2: // Profile.sample
			samples = append(samples, field.data)
		case 4: // Profile.location
			var id uint64
			var stack []uint64
			for tag, line := range profileFields(field.data) {
				switch tag {
				case 1: // Location.id
					id = line.value
				case 4: // Location.line (innermost inlined frame first)
					for tag, function := range profileFields(line.data) {
						if tag == 1 { // Line.function_id
							stack = append(stack, function.value)
						}
					}
				}
			}
			locations[id] = stack
		case 5: // Profile.function
			var id, name uint64
			for tag, value := range profileFields(field.data) {
				switch tag {
				case 1: // Function.id
					id = value.value
				case 2: // Function.name (string table index)
					name = value.value
				}
			}
			functions[id] = name
		case 6: // Profile.string_table
			strings = append(strings, field.data)
		}
	}
	out := map[string]functionTime{}
	seen := map[uint64]bool{}
	for _, sample := range samples {
		var stack, values []uint64
		for number, field := range profileFields(sample) {
			switch number {
			case 1: // Sample.location_id
				stack = appendProfileValues(stack, field.value, field.data)
			case 2: // Sample.value
				values = appendProfileValues(values, field.value, field.data)
			}
		}
		if len(values) != 2 || int64(values[1]) < 0 {
			return nil, fmt.Errorf("unexpected pprof time sample")
		}
		ns := int64(values[1])
		clear(seen)
		for i, location := range stack {
			for j, fn := range locations[location] {
				name := functions[fn]
				if name == 0 || name >= uint64(len(strings)) || seen[fn] {
					continue
				}
				seen[fn] = true
				symbol := string(strings[name])
				t := out[symbol]
				t.cumulative += ns
				if i == 0 && j == 0 {
					t.self += ns
				}
				out[symbol] = t
			}
		}
	}
	return out, nil
}

// The Go writer uses varints and length-delimited fields, including packed varints.
type profileField struct {
	value uint64
	data  []byte
}

func profileFields(data []byte) iter.Seq2[uint64, profileField] {
	return func(yield func(uint64, profileField) bool) {
		for len(data) > 0 {
			key, n := binary.Uvarint(data)
			if n <= 0 {
				return
			}
			value, m := binary.Uvarint(data[n:])
			if m <= 0 {
				return
			}
			data = data[n+m:]
			var field []byte
			switch key & 7 {
			case 0:
			case 2:
				if value > uint64(len(data)) {
					return
				}
				field, data = data[:value], data[value:]
			default:
				return
			}
			if !yield(key>>3, profileField{value: value, data: field}) {
				return
			}
		}
	}
}

func appendProfileValues(values []uint64, value uint64, packed []byte) []uint64 {
	if packed == nil {
		return append(values, value)
	}
	for len(packed) > 0 {
		v, n := binary.Uvarint(packed)
		if n <= 0 {
			break
		}
		values, packed = append(values, v), packed[n:]
	}
	return values
}
