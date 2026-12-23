package iapkit

import (
	"strings"
	"time"
)

// Rules는 앱마다 다른 결제 규칙이다. 키트는 앱의 말(연도, 칸, 코인 같은 것)을 모르고 이 값만 본다(README.md "앱 규칙").
//
// 한 번 사는 상품은 "대상(target)"에 "수량(units)"을 더한다. 대상은 문자열이고 뜻은 앱이 정한다.
//   - 예: 대상은 연도("2026"), 수량은 칸, 대상마다 3칸까지(캘린더 앱의 연도별 추가 칸 같은 것)
//   - 대상이 없는 앱(계정 전체에 붙는 상품): TargetRequired=false. 대상은 빈 문자열(”)이다
type Rules struct {
	// TargetRequired면 한 번 사는 상품은 대상이 정해져야 준다. 대상을 모르는 거래는 기록만 하고
	// 스토어 확인(소비)을 하지 않으며, 2일 안에 앱이 대상과 함께 다시 내지 않으면 환불한다(D1).
	TargetRequired bool
	// ValidTarget은 앱이 보낸 대상 값이 올바른지 본다. TargetRequired일 때만 부른다. 64자를 넘으면 부르기 전에 거절한다
	ValidTarget func(string) bool
	// Cap은 대상 하나에서 돈을 내고 살 수 있는 수량의 최대다. 0이면 상한이 없다(예약·넘김 환불을 하지 않는다)
	Cap int
	// Hold는 결제 중 예약이 상한을 잡고 있는 시간이다. 결제가 끝나거나 취소되면 앱이 바로 푼다. 0이면 5분이다
	// (0을 그대로 쓰면 예약이 만들어지자마자 끝나 두 기기가 동시에 사는 것을 막지 못한다)
	Hold time.Duration
	// Keep은 결제 의도(어느 대상에 얼마를 사려 했는지)를 기억하는 시간이다. 0이면 8일이다.
	// 알림만으로 대상을 찾으려면 스토어가 알림을 다시 보내는 기간보다 길어야 한다
	//   - 애플 v2 알림: 운영 환경에서 1·12·24·48·72시간 간격으로 다섯 번 다시 보낸다(첫 시도부터 약 6.5일)
	//   - 구글 Pub/Sub 푸시: 받지 못한 메시지를 기본 7일 보관하며 다시 보낸다
	//   - 결제가 늦게 끝나는 경우: 애플 보호자 승인 24시간, 구글 현금 결제 대기는 최대 48시간이라는 안내
	Keep time.Duration
	// Messages는 오류 코드별 사용자 문구다. 없는 코드는 Locale이 고른 기본 문구를 쓴다(앱 언어·말투에 맞춰 바꾼다)
	Messages map[string]string
	// Locale은 기본 문구의 언어다. ""과 "ko"는 한국어(DefaultMessages), "en"은 영어(DefaultMessagesEN).
	// 모르는 값은 한국어로 둔다. 서버 하나가 한 언어를 쓰며, 요청마다 언어를 바꾸지 않는다(이슈 #11 A안)
	Locale string
}

// iapHoldDefault는 Rules.Hold가 0일 때 쓰는 예약 시간이다.
const iapHoldDefault = 5 * time.Minute

// hold는 결제 중 예약 시간이다.
func (r Rules) hold() time.Duration {
	if r.Hold <= 0 {
		return iapHoldDefault
	}
	return r.Hold
}

// iapTargetMax는 대상 값의 최대 길이다(DB CHECK와 같다).
const iapTargetMax = 64

// target은 앱이 보낸 대상을 확인한다. 빈 값은 "보내지 않음"이라 ok다.
func (r Rules) target(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if !r.TargetRequired || len(raw) > iapTargetMax || r.ValidTarget == nil || !r.ValidTarget(raw) {
		return "", false
	}
	return raw, true
}

// iapKeepDefault는 Rules.Keep이 0일 때의 결제 의도 보관 시간이다.
const iapKeepDefault = 8 * 24 * time.Hour

// keep은 결제 의도를 기억하는 시간이다. 예약(Hold)보다 짧으면 Hold를 쓴다.
func (r Rules) keep() time.Duration {
	k := r.Keep
	if k <= 0 {
		k = iapKeepDefault
	}
	if h := r.hold(); k < h {
		k = h
	}
	return k
}

// message는 오류 코드의 사용자 문구다.
func (r Rules) message(code string) string {
	if m, ok := r.Messages[code]; ok {
		return m
	}
	return r.defaults()[code]
}

// defaults는 Locale이 고른 기본 문구 묶음이다.
func (r Rules) defaults() map[string]string {
	if strings.EqualFold(strings.TrimSpace(r.Locale), "en") {
		return DefaultMessagesEN
	}
	return DefaultMessages
}

// DefaultMessages는 앱이 문구를 주지 않은 오류의 기본 문구다(대상·수량을 모르는 말로 쓴다).
// 키는 문구 키다. 응답 코드와 다른 것이 있다: iap_cap_too_many → 응답 iap_cap_full, iap_granted_owner → iap_other_account,
// iap_owner_* → iap_owner_gone. 같은 응답 코드에 상황마다 다른 문구를 주려는 것이다(README의 오류 코드 표).
var DefaultMessages = map[string]string{
	"iap_cap_full":       "더 살 수 없어요",
	"iap_cap_too_many":   "남은 수량보다 많아요",
	"iap_target_busy":    "다른 기기에서 결제하고 있어요. 잠시 뒤 다시 시도해 주세요",
	"iap_target_missing": "어디에 쓸 구매인지 알 수 없어요. 문의해 주시면 확인해 드릴게요",
	"iap_sales_paused":   "지금은 구매할 수 없어요. 이미 구매한 것은 그대로 쓸 수 있어요",
	"iap_granted_owner":  "결제한 다른 계정에 넣었어요. 그 계정으로 로그인하면 보여요",
	"iap_owner_refunded": "결제한 계정이 탈퇴해 받을 수 없어요. 결제는 환불돼요",
	"iap_owner_later":    "결제한 계정이 탈퇴해 받을 수 없어요. 결제는 며칠 안에 환불돼요",
	"iap_owner_apple":    "결제한 계정이 탈퇴해 받을 수 없어요. App Store에서 환불을 요청해 주세요",
	// 공통 오류(응답 코드와 같은 키). iap_resync_failed만 운영자 다시 묻기 실패(응답 코드 iap_store_unavailable)
	"bad_request":       "요청 형식이 올바르지 않아요",
	"unauthorized":      "로그인이 필요해요",
	"not_found":         "찾을 수 없어요",
	"iap_busy":          "잠시 뒤 다시 시도해 주세요",
	"internal_error":    "서버 오류가 발생했어요",
	"iap_store_off":     "이 스토어는 지금 꺼져 있어요",
	"iap_resync_failed": "스토어에 다시 묻지 못했어요. 잠시 뒤 다시 해 주세요",
}

// DefaultMessagesEN은 DefaultMessages의 영어 묶음이다. 키는 같아야 한다(시험이 지킨다). Rules.Locale = "en"으로 고른다.
var DefaultMessagesEN = map[string]string{
	"iap_cap_full":       "You can't buy any more",
	"iap_cap_too_many":   "That is more than the remaining amount",
	"iap_target_busy":    "Another device is paying right now. Please try again in a moment",
	"iap_target_missing": "We can't tell what this purchase is for. Contact support and we'll check",
	"iap_sales_paused":   "Purchases are paused right now. What you already bought still works",
	"iap_granted_owner":  "We applied it to the account that paid. Sign in to that account to see it",
	"iap_owner_refunded": "The account that paid was deleted, so you can't receive it. The payment will be refunded",
	"iap_owner_later":    "The account that paid was deleted, so you can't receive it. The payment will be refunded within a few days",
	"iap_owner_apple":    "The account that paid was deleted, so you can't receive it. Please request a refund in the App Store",
	"bad_request":        "The request format is invalid",
	"unauthorized":       "Sign-in required",
	"not_found":          "Not found",
	"iap_busy":           "Please try again in a moment",
	"internal_error":     "A server error occurred",
	"iap_store_off":      "This store is turned off right now",
	"iap_resync_failed":  "Couldn't ask the store again. Please try again in a moment",
}
