// Package iap은 스토어(애플, 구글)와 PG(토스, payment.go)에 거래를 물어보고 그 답을 우리 형식으로 바꾼다.
// 지급 판단과 DB 저장은 여기서 하지 않는다. 결정 기록: docs/adr/0001, 0002.
package iap

import (
	"context"
	"errors"
	"strings"
	"time"

	"golang.org/x/text/language"
)

// Route는 결제 경로다. DB의 결제 경로 칸에 이 문자열이 그대로 들어간다(ADR-0002 D19).
type Route string

const (
	RouteApple  Route = "apple"
	RouteGoogle Route = "google"
)

// Env는 거래가 생긴 환경이다. 샌드박스 거래도 받되 기록해 둔다(ADR-0002 D15).
type Env string

const (
	EnvProduction Env = "production"
	EnvSandbox    Env = "sandbox"
)

// Kind는 상품 종류다. 구글은 종류마다 조회 주소가 달라서 물어볼 때 알려 줘야 한다.
type Kind string

const (
	KindSubscription Kind = "subscription"
	KindProduct      Kind = "product" // 한 번 사는 상품 (예: 코인 묶음, 광고 제거)
)

// State는 지급 판단에 쓰는 거래 상태다. 구독 만료는 여기 없다. ExpiresAt과 서버 시계로 따로 본다(ADR-0002 D23).
type State string

const (
	StatePaid     State = "paid"     // 결제 끝남
	StatePending  State = "pending"  // 결제 대기 (구글의 편의점 결제 등). 아직 지급하면 안 된다
	StateInactive State = "inactive" // 일시정지·보류·만료처럼 권한이 없는 상태. 모르는 값도 여기로 둔다
	StateRevoked  State = "revoked"  // 환불·취소
)

// Ref는 스토어에 물어볼 거래를 가리킨다. 앱이 보낸 값이라 믿지 않고 조회에만 쓴다.
type Ref struct {
	Kind Kind
	ID   string // 애플: 거래 ID. 구글: 구매 토큰
}

// Purchase는 스토어가 확인해 준 거래 한 건이다. 앱이 보낸 값이 아니라 스토어에 다시 물어 받은 값만 담는다.
type Purchase struct {
	Route                 Route
	TransactionID         string // 애플: 거래 ID. 구글: 주문 ID (없을 수 있다)
	OriginalTransactionID string // 구독이 갱신돼도 같은 값. 애플: 원 거래 ID. 구글: 구매 토큰
	BundleID              string
	ProductID             string
	PlanID                string // 구글 구독의 요금제(base plan). 애플은 상품 ID가 요금제라 비어 있다
	State                 State
	AccountToken          string // 우리가 유저마다 발급한 결제용 UUID. 스토어에 안 넘겼으면 빈 문자열(ADR-0002 D7)
	Quantity              int    // 구글 수량 구매에서 산 개수. 0이면 1개로 본다
	Env                   Env
	PurchasedAt           time.Time
	ExpiresAt             time.Time // 구독만. 없으면 zero
	// 회계용으로 거래 한 건이 결제한 서비스 기간. 현재 구독 상태 또는 권한 만료에는 쓰지 않는다.
	// 스토어에 두 시각이 모두 있을 때만 채운다.
	ServicePeriodStart time.Time
	ServicePeriodEnd   time.Time
	RevokedAt          time.Time // 환불·취소된 시각. 애플만 준다
	// 일부만 환불됐을 때 돌려준 비율. 1000분의 1퍼센트 단위(40% = 40000), 1~99999. 0이면 환불이 아니거나 전액 환불이다. 애플만 준다
	RefundMilliPercent int
	GraceUntil         time.Time // 결제 실패 유예가 끝나는 시각. 유예 중이 아니면 zero. Subscription으로 물었을 때만 채워진다
	AutoRenew          bool      // 자동 갱신이 켜져 있는가. false면 해지 예약. Subscription으로 물었을 때만 믿는다
	Acknowledged       bool      // 스토어에 확인(acknowledge)이 이미 된 거래인가. 애플은 확인이 없어 항상 true
	Consumed           bool      // 구글 한 번 사는 상품을 소비했는가. 소비하는 상품은 Acknowledged만으로 확인을 마친 것이 아니다(확인만 되고 소비 안 된 구매는 다시 살 수 없음)
	LinkedID           string    // 구글: 이 구독이 대신하는 옛 구독의 구매 토큰(요금제 변경, 만료 전 재가입). 옛 줄기는 끝내야 한다
	Currency           string    // ISO 4217. 구글은 주문 조회(orders.get)로 채우고, 실패하면 비어 있다
	PriceMilli         int64     // 금액 x 1000 (ADR-0002 D20). 구글은 주문의 total(세금·할인 반영), 주문 조회가 실패하면 0
	Country            string    // 판매 국가. ISO 3166-1 두 글자(KR). 모르는 코드는 빈 값
	// 아래는 구독 예외 상황(이슈 #12~#14)이다. 지급 판단에 쓰지 않는다. 기록과 고지, 운영 통계용이다
	BillingRetry        bool      // 결제 재시도 중(애플 billing retry, 구글 계정 보류). 권한은 없다(State는 Inactive). Subscription으로 물었을 때만 믿는다
	OfferKind           string    // 이 회차에 적용된 혜택(OfferFreeTrial 등). 없으면 빈 값
	PriceChange         string    // 가격 변경 동의 상태(PriceChangePending 등). 없으면 빈 값. Subscription으로 물었을 때만 믿는다
	PriceChangeDeadline time.Time // 동의 기한 또는 새 가격이 적용될 예정 시각. 모르면 zero
	// 애플: 다음 갱신 때 바뀔 상품(같은 구독 그룹의 다른 요금제로 바꾸기를 예약했을 때, 갱신 정보의 autoRenewProductId).
	// 바뀌지 않거나 자동 갱신이 꺼져 있으면 빈 값. 구글은 미뤄진 새 요금제를 별도 항목으로 주고 그 항목을 지금 구독으로 읽어 쓰지 않는다
	NextProductID string
}

// 구독 회차에 적용된 혜택(Purchase.OfferKind). DB의 offer_kind 칸에 이 문자열이 그대로 들어간다.
const (
	OfferFreeTrial  = "free_trial"  // 무료 체험
	OfferIntroPrice = "intro_price" // 첫 구독 할인 가격
	OfferPromotion  = "promotion"   // 프로모션·오퍼 코드 같은 그 밖의 할인
)

// 가격 변경 동의 상태(Purchase.PriceChange). DB의 price_change 칸에 이 문자열이 그대로 들어간다.
const (
	PriceChangePending  = "pending"  // 인상에 사용자의 동의가 필요하고 아직 동의하지 않았다. 끝내 동의하지 않으면 구독이 끝난다
	PriceChangeAgreed   = "agreed"   // 동의했다. 다음 갱신부터 새 가격이다
	PriceChangeNotified = "notified" // 동의가 필요 없는 인상(알림만 간다)
)

// ErrNotFound는 스토어에 그 거래가 없다는 뜻이다. 통신 실패와 구분해서 다룬다.
var ErrNotFound = errors.New("iap: 스토어에 없는 거래")

// ErrBadNotice는 알림 본문의 형식이 틀렸다는 뜻이다. 서명 확인 실패와 구분한다(형식이 틀린 것은 다시 받아도 같다).
var ErrBadNotice = errors.New("iap: 알림 형식이 다름")

// ErrBadProof는 앱이 낸 구매 증거가 스토어가 서명한 것이 아니거나 형식이 틀렸다는 뜻이다.
var ErrBadProof = errors.New("iap: 구매 증거가 올바르지 않음")

// Store는 결제 경로 하나다. 애플·구글 구현과 시험용 가짜가 이 모양을 따른다.
// 메서드는 필요해질 때 늘린다(구독 상태 조회, 알림 해석, 확인은 이슈 #10~#12).
type Store interface {
	Route() Route
	// AppID는 이 스토어에서 우리 앱을 가리키는 값이다(애플 번들 ID, 구글 패키지 이름). Check의 기준으로 쓴다.
	AppID() string
	// Verify는 앱이 낸 구매 증거에서 조회할 대상을 꺼낸다. 증거를 가졌다는 것이 "내가 산 사람"이라는 근거다.
	//   - 애플: 스토어가 서명한 거래(JWS)여야 한다. 서명을 확인하고 거래 ID를 꺼낸다.
	//     거래 ID만 받지 않는 이유: 숫자라서 추측할 수 있고, 추측한 번호로 남의 구매를 낼 수 있다.
	//   - 구글: 구매 토큰 그대로다. 토큰 자체가 추측할 수 없는 비밀 값이다.
	// 서명이 틀리면 ErrBadProof, 다른 앱의 거래면 ErrWrongApp이다.
	Verify(kind Kind, proof string) (Ref, error)
	// Lookup은 스토어에 다시 물어본다. 없으면 ErrNotFound를 감싼 오류를 돌려준다.
	Lookup(ctx context.Context, ref Ref) (Purchase, error)
	// Subscription은 구독 한 줄기의 지금 상태를 묻는다. 알림을 받았을 때와 정기 대조에서 쓴다.
	// originalID는 Purchase.OriginalTransactionID다(애플: 원 거래 ID, 구글: 구매 토큰).
	// 돌려주는 Purchase는 그 줄기의 가장 최근 거래이고 State, ExpiresAt, GraceUntil, AutoRenew가 지금 상태다.
	Subscription(ctx context.Context, originalID string) (Purchase, error)
	// Confirm은 지급을 마쳤다고 스토어에 알린다. 구글은 3일 안에 하지 않으면 자동 환불된다. DB 커밋 뒤에 부른다.
	// consume이 true면 한 번 사는 상품을 소비 처리한다(같은 상품을 다시 살 수 있게 된다). 구독에는 쓰지 않는다.
	// 애플은 앱이 거래를 끝내므로 아무 일도 하지 않는다.
	Confirm(ctx context.Context, ref Ref, productID string, consume bool) error
}

// Refunder는 개발자가 거래를 환불할 수 있는 스토어다. 구글만 된다(Play Developer API orders.refund).
// 애플은 개발자가 환불하는 API가 없다. 사용자가 애플에 직접 요청해야 한다.
// 쓰는 곳: 주지 않은 한 번 사는 상품 거래. 대상의 상한을 넘음(ADR-0002 D1), 대상을 끝내 모름, 결제한 계정이 탈퇴(D8)
type Refunder interface {
	// Refund는 주문을 환불한다. orderID는 Purchase.TransactionID다(구글 주문 ID). 비어 있으면 오류다(프로모션 코드 구매 등).
	Refund(ctx context.Context, orderID string) error
}

// Extender는 구독 기간을 무료로 늘릴 수 있는 스토어다(서비스 장애 보상).
//   - 애플: Extend a Subscription Renewal Date. 한 번에 1~90일, 한 사람에게 365일 동안 2번까지. 되돌릴 수 없다.
//     결제 이력이 있는 유효한 구독만 된다(무료 체험 중, 결제 재시도 중, 만료된 구독은 안 된다). 성공하면 애플이 고객에게 메일을 보낸다
//   - 구글: purchases.subscriptionsv2.defer. 다음 결제일을 미룬다. 구글은 고객에게 따로 알리지 않는다
//
// 늘어난 만료일은 돌려주지 않는다. 부른 쪽이 Subscription으로 다시 물어 맞춘다(알림 RENEWAL_EXTENDED, SUBSCRIPTION_DEFERRED도 온다).
// 구글은 같은 요청을 두 번 보내면 두 번 늘어난다. 부르는 쪽이 한 번만 부르게 기록해야 한다(iap_extensions)
type Extender interface {
	// Extend는 구독 1건(originalID)의 기간을 days일 늘린다. requestID는 이 요청의 이름이다(애플이 같은 요청의 재전송을 가리는 데 쓴다. 128자까지).
	Extend(ctx context.Context, originalID string, days int, requestID string) error
}

// ExtendMaxDays는 한 번에 늘릴 수 있는 날수다(애플의 상한에 맞춘다).
const ExtendMaxDays = 90

// Prober는 알림이 우리 서버까지 오는지 스토어에 시험해 달라고 할 수 있는 스토어다. 애플만 된다(테스트 알림 요청).
// 구글은 Pub/Sub 쪽 지표(확인 안 된 메시지의 나이)를 봐야 해서 여기에 없다.
// 쓰는 곳: 알림 끊김 감지. 알림은 "안 온 것"이 조용해서, 받은 기록만으로는 끊긴 것과 일이 없는 것을 가르지 못한다
// ErrProbeNotReady는 시험할 수 없는 상태다(애플: 앱이 아직 출시 전이라 운영 API가 401을 준다). 고장이 아니라 "아직"이다
var ErrProbeNotReady = errors.New("iap: probe not ready")

type Prober interface {
	// Probe는 연결 확인용 알림을 보내 달라고 요청하고, 결과를 물을 때 쓸 표를 돌려준다.
	Probe(ctx context.Context) (token string, err error)
	// ProbeResult는 그 알림을 스토어가 우리 서버에 전달했는지 묻는다.
	// sent가 false면 스토어가 아직 보내 보지 않았다. true면 result가 마지막 전달 시도의 결과이고 ok가 성공 여부다.
	ProbeResult(ctx context.Context, token string) (result string, ok, sent bool, err error)
}

// Notice는 스토어가 보낸 알림에서 꺼낸 것이다. 알림 내용으로 상태를 판단하지 않는다.
// "이 거래를 다시 물어보라"는 신호로만 쓰고, 상태는 Lookup·Subscription의 답으로 정한다.
type Notice struct {
	Route      Route
	ID         string    // 알림 ID. 같은 알림이 다시 와도 같다(애플 notificationUUID, 구글 Pub/Sub messageId)
	Type       string    // 스토어가 준 종류 그대로. 기록용
	Env        Env       // 구글 알림에는 없어서 빈 값
	SentAt     time.Time // 스토어가 알림을 만든 시각
	Test       bool      // 연결 확인용 알림. 처리할 것이 없다
	Target     *Ref      // 다시 물어볼 거래. 없으면 nil
	OriginalID string    // 구독 1건. Subscription에 넘길 값. 구독 알림이 아니면 빈 값
	OrderID    string    // 구글 환불 알림의 주문 ID
	Voided     bool      // 구글의 환불·취소 알림
	// ExternalToken은 애플 EXTERNAL_PURCHASE_TOKEN 알림의 외부 구매 토큰이다(보고하지 않은 토큰, 커스텀 링크 토큰 알림)
	ExternalToken *ExternalPurchaseToken
}

// Country는 스토어가 준 나라 코드를 ISO 3166-1 두 글자로 맞춘다.
// 애플 storefront는 세 글자(KOR), 구글 regionCode는 두 글자(KR)라 그대로 넣으면 같은 나라가 둘로 나뉜다.
// 모르는 코드는 빈 값이다(저장할 때 NULL). 나라 코드는 지급 판단에 쓰지 않는다.
func Country(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "XKS" { // 애플의 코소보. ISO에 없는 코드라 라이브러리가 모른다. 구글은 XK
		return "XK"
	}
	r, err := language.ParseRegion(code)
	if err != nil || !r.IsCountry() {
		return ""
	}
	return r.String()
}
