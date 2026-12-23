package iapkit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 다른 사이트의 페이지가 보낸 바꾸는 요청은 Admin이 맞다고 해도 운영자 요청이 아니다
func TestAdminRejectsCrossSiteWrites(t *testing.T) {
	k := &Kit{Admin: func(*http.Request) bool { return true }}
	for _, c := range []struct {
		method, site string
		want         bool
	}{
		{"POST", "cross-site", false},
		{"DELETE", "Cross-Site", false},
		{"POST", "same-origin", true},
		{"POST", "same-site", true},
		{"POST", "none", true},
		{"POST", "", true},
		{"GET", "cross-site", true},
	} {
		r := httptest.NewRequest(c.method, "/admin/iap/grants", nil)
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if got := k.adminOK(r); got != c.want {
			t.Errorf("%s %q: %v, want %v", c.method, c.site, got, c.want)
		}
	}
}

// 분개 키에는 스토어 거래 번호가 들어 있다. 오류 문구는 로그와 경보로 나가므로 키가 없어야 한다
func TestJournalCheckHidesTransactionID(t *testing.T) {
	const txn = "GPA.1234-5678-9012-34567"
	ok := iapJournalEntry{Key: "purchase:google:" + txn, Kind: "purchase", TransactionID: txn, Currency: "KRW", OccurredAt: time.Unix(1, 0)}
	noCurrency, badLine, unbalanced := ok, ok, ok
	noCurrency.Currency = ""
	badLine.Lines = []iapJournalLine{{Account: "nope", Debit: 1}}
	unbalanced.Lines = []iapJournalLine{{Account: "revenue", Credit: 1}}
	for name, e := range map[string]iapJournalEntry{"통화 없음": noCurrency, "줄 없음": ok, "모르는 계정": badLine, "합이 다름": unbalanced} {
		err := e.check()
		if err == nil {
			t.Errorf("%s: 오류가 없다", name)
		} else if strings.Contains(err.Error(), txn) || !strings.Contains(err.Error(), "purchase") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
