package workflow

import (
	"strconv"
)

// TokenPrice is the operator's price of one model (execution.token_prices),
// in millionths of a USD per million tokens, so that 1.25 USD per
// million tokens is 1250000 and an estimate is exact integer arithmetic.
// CacheRead and CacheWrite are nil when the entry gives no price for them.
type TokenPrice struct {
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  *int64 `json:"cache_read,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
}

// Bounds of execution.token_prices.
const (
	// MaxTokenPrice is the highest price, in USD per million tokens.
	MaxTokenPrice = 1000
	// TokenPriceDecimals is the most fraction digits a price may have.
	TokenPriceDecimals = 6
	// MaxModelNameBytes bounds a model name in token_prices.
	MaxModelNameBytes = 200
)

// TokenPriceUSD renders a price in millionths of a USD per million tokens as
// USD per million tokens, e.g. 1250000 as "1.25".
func TokenPriceUSD(micros int64) string {
	return strconv.FormatFloat(float64(micros)/1e6, 'f', -1, 64)
}
