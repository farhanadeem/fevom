package fido

import (
	"encoding/binary"
	"errors"
	"sort"
)

var errCBOR = errors.New("cbor: malformed")

func head(b []byte, major byte, n uint64) []byte {
	switch {
	case n < 24:
		return append(b, major<<5|byte(n))
	case n < 1<<8:
		return append(b, major<<5|24, byte(n))
	case n < 1<<16:
		return binary.BigEndian.AppendUint16(append(b, major<<5|25), uint16(n))
	case n < 1<<32:
		return binary.BigEndian.AppendUint32(append(b, major<<5|26), uint32(n))
	}
	return binary.BigEndian.AppendUint64(append(b, major<<5|27), n)
}

func encode(b []byte, v any) []byte {
	switch v := v.(type) {
	case int:
		return encode(b, int64(v))
	case int64:
		if v < 0 {
			return head(b, 1, uint64(-1-v))
		}
		return head(b, 0, uint64(v))
	case uint64:
		return head(b, 0, v)
	case []byte:
		return append(head(b, 2, uint64(len(v))), v...)
	case string:
		return append(head(b, 3, uint64(len(v))), v...)
	case bool:
		if v {
			return append(b, 0xf5)
		}
		return append(b, 0xf4)
	case []any:
		b = head(b, 4, uint64(len(v)))
		for _, e := range v {
			b = encode(b, e)
		}
		return b
	case map[int]any:
		m := map[any]any{}
		for k, e := range v {
			m[int64(k)] = e
		}
		return encode(b, m)
	case map[string]any:
		m := map[any]any{}
		for k, e := range v {
			m[k] = e
		}
		return encode(b, m)
	case map[any]any:
		type kv struct {
			k []byte
			v any
		}
		var kvs []kv
		for k, e := range v {
			kvs = append(kvs, kv{encode(nil, k), e})
		}
		sort.Slice(kvs, func(i, j int) bool {
			if len(kvs[i].k) != len(kvs[j].k) {
				return len(kvs[i].k) < len(kvs[j].k)
			}
			return string(kvs[i].k) < string(kvs[j].k)
		})
		b = head(b, 5, uint64(len(kvs)))
		for _, e := range kvs {
			b = encode(append(b, e.k...), e.v)
		}
		return b
	}
	panic("cbor: cannot encode")
}

func decode(b []byte) (any, []byte, error) {
	return decodeDepth(b, 0)
}

func decodeDepth(b []byte, depth int) (any, []byte, error) {
	if len(b) == 0 || depth > 16 {
		return nil, nil, errCBOR
	}
	major, info := b[0]>>5, b[0]&31
	b = b[1:]
	var n uint64
	switch {
	case info < 24:
		n = uint64(info)
	case info == 24 && len(b) >= 1:
		n, b = uint64(b[0]), b[1:]
	case info == 25 && len(b) >= 2:
		n, b = uint64(binary.BigEndian.Uint16(b)), b[2:]
	case info == 26 && len(b) >= 4:
		n, b = uint64(binary.BigEndian.Uint32(b)), b[4:]
	case info == 27 && len(b) >= 8:
		n, b = binary.BigEndian.Uint64(b), b[8:]
	default:
		return nil, nil, errCBOR
	}
	switch major {
	case 0:
		return int64(n), b, nil
	case 1:
		return -1 - int64(n), b, nil
	case 2, 3:
		if n > uint64(len(b)) {
			return nil, nil, errCBOR
		}
		if major == 2 {
			return append([]byte(nil), b[:n]...), b[n:], nil
		}
		return string(b[:n]), b[n:], nil
	case 4:
		if n > uint64(len(b)) {
			return nil, nil, errCBOR
		}
		a := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			var e any
			var err error
			if e, b, err = decodeDepth(b, depth+1); err != nil {
				return nil, nil, err
			}
			a = append(a, e)
		}
		return a, b, nil
	case 5:
		if n > uint64(len(b)) {
			return nil, nil, errCBOR
		}
		m := make(map[any]any, n)
		for i := uint64(0); i < n; i++ {
			var k, e any
			var err error
			if k, b, err = decodeDepth(b, depth+1); err != nil {
				return nil, nil, err
			}
			if e, b, err = decodeDepth(b, depth+1); err != nil {
				return nil, nil, err
			}
			m[k] = e
		}
		return m, b, nil
	case 7:
		switch info {
		case 20:
			return false, b, nil
		case 21:
			return true, b, nil
		case 22:
			return nil, b, nil
		}
	}
	return nil, nil, errCBOR
}
