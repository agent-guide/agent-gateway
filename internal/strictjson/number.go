package strictjson

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
)

// Int converts a JSON number without rounding fractional values or large
// integers. Decimal and exponent forms are valid for integral options.
func Int(n json.Number) (int, bool) {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		i, err := strconv.Atoi(s)
		return i, err == nil
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	i := r.Num().Int64()
	return int(i), int64(int(i)) == i
}
