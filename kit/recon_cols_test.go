package iapkit

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// 칸이 지나치게 많은 줄은 나누기 전에 거절한다
func TestReconColumnLimit(t *testing.T) {
	for _, c := range []struct {
		kind, sep string
		cols      int
	}{
		{reconGoogleSales, ",", iapReconMaxCols + 1},
		{reconGoogleSales, ",", 100 * iapReconMaxCols},
		{reconAppleFinancial, "\t", iapReconMaxCols + 1},
	} {
		_, err := iapParseReport(c.kind, []byte("a\n"+strings.Repeat(c.sep, c.cols-1)+"\n"), time.UTC)
		if !errors.Is(err, errReconCols) {
			t.Errorf("%s %d칸: %v", c.kind, c.cols, err)
		}
	}
}
