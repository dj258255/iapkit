package iap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// 스토어 밖 결제(PG)의 공급자 층(spec.md 16장). 스토어(Store)와 같은 자리에 두고, 테이블 · 지급 판단은 여기서 하지 않는다.
// 키트(iapkit)를 쓰지 않고 이 층만 가져다 자기 테이블에 저장해도 된다(spec.md 6.2).

// PayState는 공급자가 알려 준 결제 상태를 키트의 말로 바꾼 것이다(spec.md 16.4). 원래 글자는 Payment.ProviderState에 둔다.
type PayState string

const (
	PayPending         PayState = "pending"          // 결제창을 열었고 승인 전(토스 READY, IN_PROGRESS)
	PayWaitingDeposit  PayState = "waiting_deposit"  // 가상 계좌 발급, 입금 전
	PayPaid            PayState = "paid"             // 결제 끝(토스 DONE)
	PayPartialCanceled PayState = "partial_canceled" // 일부 취소
	PayCanceled        PayState = "canceled"         // 전액 취소
	PayFailed          PayState = "failed"           // 승인 실패 · 중단(토스 ABORTED)
	PayExpired         PayState = "expired"          // 기한이 지나 끝남(토스 EXPIRED)
)

// Payment는 공급자에 다시 물어 받은 결제 한 건이다. 앱이나 웹훅 본문이 보낸 값은 담지 않는다.
// 금액은 모두 그 통화의 최소 단위 정수다(원, 센트). 공급자 단위와의 변환은 각 구현이 한다.
type Payment struct {
	Route         Route
	ProviderKey   string // 공급자 결제 키(토스 paymentKey). 원장의 transaction_id가 된다
	OrderID       string // 서버가 만든 주문 번호
	State         PayState
	ProviderState string // 공급자의 원래 상태 글자(DONE 등). 판단에 쓰지 않는다
	Method        string // 결제 수단(공급자 글자 그대로. 토스: 카드, 가상계좌 …)
	Amount        int64  // 결제 금액
	Balance       int64  // 취소하고 남은 금액
	Currency      string // ISO 4217
	Country       string // ISO 3166-1 두 글자. 모르면 빈 값
	ApprovedAt    time.Time
	DepositDue    time.Time // 가상 계좌 입금 기한. 없으면 zero
	DepositSecret string    // 가상 계좌 입금 알림을 대조하는 값(토스 secret). 로그에 남기지 않는다
	Cancels       []PayCancel
	FailCode      string // 실패 사유 코드(있을 때)
	// Raw는 조회 응답 원본에서 결제 수단 식별자와 비밀 값(입금 secret, 가상 계좌 번호, 환불 계좌)을 지운 JSON이다.
	// 카드 번호는 공급자가 가린 값이지만 이것도 지운다. 키트는 이 값을 그대로 저장한다
	Raw []byte
}

// PayCancel은 취소 한 건이다. 부분 취소를 여러 번 하면 여러 건이다.
type PayCancel struct {
	Key    string // 공급자 취소 거래 키(토스 transactionKey). 결제 안에서 유일
	Amount int64
	Reason string
	At     time.Time
}

// Canceled는 취소 금액의 합이다.
func (p Payment) Canceled() int64 {
	var n int64
	for _, c := range p.Cancels {
		n += c.Amount
	}
	return n
}

// ConfirmRequest는 결제창에서 돌아온 결제를 승인하는 요청이다.
type ConfirmRequest struct {
	ProviderKey    string
	OrderID        string
	Amount         int64 // 서버가 정해 둔 금액(최소 단위)
	Currency       string
	IdempotencyKey string // 같은 승인을 다시 부를 때 같은 값(spec.md 16.13)
}

// CancelRequest는 취소 요청이다. Amount가 0이면 남은 금액 전부다.
type CancelRequest struct {
	ProviderKey    string
	Amount         int64
	Currency       string
	Reason         string
	IdempotencyKey string
}

// PaymentHint는 웹훅 본문에서 꺼낸 "어느 결제를 다시 볼지"다. 상태는 담지 않는다(본문을 믿지 않는다).
type PaymentHint struct {
	ProviderKey   string // 있으면 이 키로 조회한다
	OrderID       string // 결제 키가 없는 알림(가상 계좌 입금)은 주문 번호로 우리 줄을 찾는다
	DedupID       string // 같은 알림을 거르는 값. 공급자 이벤트 ID가 없으면 본문 해시
	Kind          string // 알림 종류(기록용)
	DepositSecret string // 입금 알림의 secret. 조회한 결제의 DepositSecret과 같아야 받는다
}

// PaymentProvider는 PG 하나다. 토스 구현과 시험용 가짜가 이 모양을 따른다.
// 모든 메서드는 공급자에 다시 물은 결과만 돌려준다.
type PaymentProvider interface {
	Route() Route
	// Env는 이 공급자 설정이 시험용인지다(토스: test_ 키면 샌드박스). 결제 시도와 원장 줄에 그대로 적는다
	Env() Env
	// Confirm은 결제를 승인한다. 거절이면 *PaymentError(Final), 결과를 모르면 ErrPaymentUnknown을 감싼 오류다.
	// 결과를 모르면 같은 IdempotencyKey로 다시 부르거나 Get으로 확인한다
	Confirm(ctx context.Context, req ConfirmRequest) (Payment, error)
	// Get은 결제 키로 지금 상태를 묻는다. 없으면 ErrNotFound를 감싼 오류다.
	Get(ctx context.Context, providerKey string) (Payment, error)
	// Cancel은 전액 또는 일부를 취소한다. 응답은 취소가 반영된 결제다.
	Cancel(ctx context.Context, req CancelRequest) (Payment, error)
	// ParseWebhook은 알림 본문을 확인하고(서명 키를 줬으면 서명도) 다시 볼 결제를 꺼낸다.
	// 형식이 틀리면 ErrBadNotice, 서명이 틀리면 ErrBadSignature다.
	ParseWebhook(header http.Header, body []byte) (PaymentHint, error)
}

// ErrPaymentUnknown은 결제 호출의 결과를 모른다는 뜻이다(시간 초과, 공급자 5xx, 같은 멱등 키가 처리 중).
// 돈이 나갔을 수도 있으므로 실패로 보지 않는다. 같은 멱등 키로 다시 부르거나 조회로 닫는다(spec.md 16.9).
var ErrPaymentUnknown = errors.New("iap: 결제 결과를 모름")

// ErrBadSignature는 알림 서명이 맞지 않는다는 뜻이다.
var ErrBadSignature = errors.New("iap: 알림 서명이 맞지 않음")

// PaymentError는 공급자가 결과를 알려 준 오류다. Final이면 같은 요청을 다시 해도 같다(카드 거절, 취소할 수 없는 금액 등).
type PaymentError struct {
	Status  int    // 공급자 HTTP 상태
	Code    string // 공급자 오류 코드
	Message string
	Final   bool
}

func (e *PaymentError) Error() string {
	return fmt.Sprintf("iap: payment %d %s: %s", e.Status, e.Code, e.Message)
}

// IsPaymentFinal은 err가 "다시 해도 같은 거절"인지다.
func IsPaymentFinal(err error) bool {
	var pe *PaymentError
	return errors.As(err, &pe) && pe.Final
}

// currencyExp는 통화의 최소 단위 자릿수다(ISO 4217). 모르는 통화는 받지 않는다: 지수를 틀리면 금액이 100배 틀린다.
var currencyExp = map[string]int{"KRW": 0, "JPY": 0, "USD": 2, "EUR": 2, "GBP": 2, "KWD": 3, "BHD": 3}

// CurrencyExp는 통화의 최소 단위 자릿수와 아는 통화인지다.
func CurrencyExp(currency string) (int, bool) {
	e, ok := currencyExp[strings.ToUpper(currency)]
	return e, ok
}

// MajorString은 최소 단위 정수를 공급자에 넘길 10진 글자로 바꾼다(1050 USD 센트 → "10.50"). 실수를 거치지 않는다.
func MajorString(minor int64, currency string) (string, error) {
	exp, ok := CurrencyExp(currency)
	if !ok {
		return "", fmt.Errorf("iap: unsupported currency %q", currency)
	}
	if minor < 0 {
		return "", fmt.Errorf("iap: negative amount %d", minor)
	}
	s := fmt.Sprintf("%0*d", exp+1, minor)
	if exp == 0 {
		return s, nil
	}
	return s[:len(s)-exp] + "." + s[len(s)-exp:], nil
}

// MinorFrom은 공급자가 준 10진 글자("10.5", "4900")를 최소 단위 정수로 바꾼다. 자릿수가 통화보다 많으면 오류다(반올림하지 않는다).
func MinorFrom(major, currency string) (int64, error) {
	exp, ok := CurrencyExp(currency)
	if !ok {
		return 0, fmt.Errorf("iap: unsupported currency %q", currency)
	}
	whole, frac, dotted := strings.Cut(strings.TrimSpace(major), ".")
	if whole == "" || strings.HasPrefix(whole, "-") || strings.HasPrefix(whole, "+") || (dotted && frac == "") {
		return 0, fmt.Errorf("iap: bad amount %q", major)
	}
	frac = strings.TrimRight(frac, "0")
	if len(frac) > exp {
		return 0, fmt.Errorf("iap: amount %q has more digits than %s allows", major, currency)
	}
	frac += strings.Repeat("0", exp-len(frac))
	var n int64
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("iap: bad amount %q", major)
		}
		if n > (1<<62)/10 {
			return 0, fmt.Errorf("iap: amount %q too large", major)
		}
		n = n*10 + int64(c-'0')
	}
	return n, nil
}
