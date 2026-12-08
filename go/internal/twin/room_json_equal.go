package twin

import (
	"bytes"
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
)

// Clients may re-encode immutable JSON assets while editing room metadata.
// Compare values exactly, including numeric values, and retain the original
// stored bytes. Array order and every object field remain significant.
func sameJSONAsset(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	if !json.Valid(a) || !json.Valid(b) {
		return false
	}
	decode := func(raw []byte) (any, error) {
		var value any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		err := d.Decode(&value)
		return value, err
	}
	x, err := decode(a)
	if err != nil {
		return false
	}
	y, err := decode(b)
	if err != nil {
		return false
	}
	return sameJSONValue(x, y)
}

func sameJSONValue(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, exists := y[k]
			if !exists || !sameJSONValue(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameJSONValue(x[i], y[i]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		// Avoid unbounded allocation on adversarial exponents. Real site
		// coordinates and metadata are many orders of magnitude below this.
		bounded := func(n json.Number) bool {
			if len(n) > 128 {
				return false
			}
			if i := strings.IndexAny(string(n), "eE"); i >= 0 {
				e, err := strconv.Atoi(string(n)[i+1:])
				return err == nil && e >= -10000 && e <= 10000
			}
			return true
		}
		if !bounded(x) || !bounded(y) {
			return false
		}
		xr, ok := new(big.Rat).SetString(string(x))
		if !ok {
			return false
		}
		yr, ok := new(big.Rat).SetString(string(y))
		return ok && xr.Cmp(yr) == 0
	default:
		return a == b
	}
}
