package iapkit

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 정기 결제(빌링키, #107) 시험. 실제 PostgreSQL과 가짜 빌러(iap.FakeBiller)를 쓴다.
type billEnv struct {
	*iapEnv
	pg      *iap.FakeBiller
	product string // 웹 구독 상품(권한 plus, 월 9900원)
}

func newBillEnv(t *testing.T) *billEnv {
	e := newIAPEnv(t)
	b := &billEnv{iapEnv: e, pg: iap.NewFakeBiller("toss"), product: iapTestID(t, "web.plus")}
	for _, q := range []string{
		`INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('toss',$1,'subscription','plus',NULL)`,
		`INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('toss',$1,'','month')`,
		`INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('toss',$1,'KRW',9900)`,
	} {
		if _, err := e.db.Exec(e.ctx, q, b.product); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.Payments = map[iap.Route]iap.PaymentProvider{"toss": b.pg}
	e.srv.BillingKeys = map[string][]byte{"k1": bytes.Repeat([]byte{7}, 32)}
	e.srv.BillingKeyID = "k1"
	e.h = e.srv.Handler()
	return b
}

// subscribe는 카드 등록 창을 거쳐 구독을 연다. 응답 코드와 본문, 구독 번호를 준다
func (b *billEnv) subscribe(token string) (int, map[string]any, string) {
	b.t.Helper()
	code, start := b.call("POST", "/iap/web/billing/start", token, map[string]any{"route": "toss", "productId": b.product})
	if code != 200 {
		return code, start, ""
	}
	ref := start["customerRef"].(string)
	code, body := b.call("POST", "/iap/web/billing/confirm", token, map[string]any{"route": "toss", "productId": b.product,
		"customerRef": ref, "params": map[string]string{"authKey": "auth_1", "customerKey": ref}, "termsVersion": "2026-12"})
	var orig string
	_ = b.db.QueryRow(b.ctx, `SELECT original_id FROM iap_subscriptions WHERE route='toss' AND product_id=$1 ORDER BY created_at DESC LIMIT 1`, b.product).Scan(&orig)
	return code, body, orig
}

type billSub struct {
	state       string
	expires     time.Time
	grace       *time.Time
	autoRenew   bool
	cycle       int
	retries     int
	nextCharge  *time.Time
	ledgerLines int
}

func (b *billEnv) sub(orig string) billSub {
	b.t.Helper()
	var s billSub
	if err := b.db.QueryRow(b.ctx, `SELECT s.state, s.expires_at, s.grace_until, s.auto_renew, ws.cycle, ws.retry_count, ws.next_charge_at,
			(SELECT count(*) FROM iap_purchases p WHERE p.route='toss' AND p.original_id=s.original_id)
		FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		WHERE s.route='toss' AND s.original_id=$1`, orig).Scan(&s.state, &s.expires, &s.grace, &s.autoRenew, &s.cycle, &s.retries, &s.nextCharge, &s.ledgerLines); err != nil {
		b.t.Fatal(err)
	}
	return s
}

// due는 다음 회차를 지금 걸리게 한다(시계를 앞당기는 대신)
func (b *billEnv) due(orig string) {
	b.t.Helper()
	if _, err := b.db.Exec(b.ctx, `UPDATE iap_web_subscriptions SET next_charge_at=now() - interval '1 second' WHERE route='toss' AND original_id=$1`, orig); err != nil {
		b.t.Fatal(err)
	}
}

func (b *billEnv) lastOrig() string {
	b.t.Helper()
	var orig string
	if err := b.db.QueryRow(b.ctx, `SELECT original_id FROM iap_subscriptions WHERE route='toss' AND product_id=$1 ORDER BY created_at DESC LIMIT 1`, b.product).Scan(&orig); err != nil {
		b.t.Fatal(err)
	}
	return orig
}

func (b *billEnv) sweep() {
	b.t.Helper()
	if _, err := b.srv.iapSweep(b.ctx); err != nil {
		b.t.Fatal(err)
	}
}

func (b *billEnv) lastPay(orig string) (state, providerState, key string, id int64) {
	b.t.Helper()
	if err := b.db.QueryRow(b.ctx, `SELECT state, coalesce(provider_state,''), coalesce(provider_key,''), id FROM iap_payments
		WHERE route='toss' AND subscription_id=$1 ORDER BY id DESC LIMIT 1`, orig).Scan(&state, &providerState, &key, &id); err != nil {
		b.t.Fatal(err)
	}
	return
}

func (b *billEnv) count(q string, args ...any) int {
	b.t.Helper()
	var n int
	if err := b.db.QueryRow(b.ctx, q, args...).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func TestBillingSubscribeRenewCancel(t *testing.T) {
	b := newBillEnv(t)
	token, user := b.user()
	code, body, orig := b.subscribe(token)
	if code != 200 || body["status"] != "granted" || !plusIn(body) {
		t.Fatalf("구독 %d %v", code, body)
	}
	s := b.sub(orig)
	if s.state != "paid" || !s.autoRenew || s.cycle != 2 || s.retries != 0 || s.ledgerLines != 1 || s.nextCharge == nil {
		t.Fatalf("첫 회차 뒤 %+v", s)
	}
	if d := s.expires.Sub(*s.nextCharge); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("다음 결제는 만료 하루 전: %v", d)
	}
	if n := b.count(`SELECT count(*) FROM iap_consents WHERE user_id=$1 AND kind='terms' AND version='2026-12'`, user); n != 1 {
		t.Fatalf("약관 증적 %d", n)
	}
	// 결제 완료 고지의 만료 시각은 구독의 만료 시각이다
	if n := b.count(`SELECT count(*) FROM iap_notices n JOIN iap_subscriptions s ON s.user_id=n.user_id AND s.original_id=$2
		WHERE n.user_id=$1 AND n.kind='purchase_done' AND (n.params->>'expiresAt')::timestamptz = date_trunc('second', s.expires_at)`, user, orig); n != 1 {
		t.Fatalf("결제 완료 고지의 만료 시각 %d", n)
	}
	// 빌링키는 잠가 둔다(평문이 DB에 없다)
	if n := b.count(`SELECT count(*) FROM iap_billing_keys WHERE user_id=$1 AND position('bk_'::bytea in key_cipher) > 0`, user); n != 0 {
		t.Fatal("빌링키가 평문으로 들어갔다")
	}
	// 같은 권한을 또 열 수 없다
	if code, body := b.call("POST", "/iap/web/billing/start", token, map[string]any{"route": "toss", "productId": b.product}); code != 409 || errCode(body) != "iap_already_entitled" {
		t.Fatalf("중복 구독 %d %v", code, body)
	}

	// 갱신
	b.due(orig)
	b.sweep()
	s2 := b.sub(orig)
	if s2.cycle != 3 || s2.ledgerLines != 2 || !s2.expires.After(s.expires.Add(27*24*time.Hour)) || s2.grace != nil {
		t.Fatalf("갱신 뒤 %+v (전 만료 %v)", s2, s.expires)
	}
	if b.pg.Calls["ChargeBillingKey"] != 2 {
		t.Fatalf("청구 %d번", b.pg.Calls["ChargeBillingKey"])
	}
	// 한 번 더 돌려도 때가 아니면 걸지 않는다
	b.sweep()
	if b.pg.Calls["ChargeBillingKey"] != 2 {
		t.Fatal("때가 아닌데 걸었다")
	}

	// 목록
	code, list := b.call("GET", "/iap/web/billing", token, nil)
	cards, _ := list["cards"].([]any)
	subs, _ := list["subscriptions"].([]any)
	if code != 200 || len(cards) != 1 || len(subs) != 1 || cards[0].(map[string]any)["inUse"] != true {
		t.Fatalf("목록 %d %v", code, list)
	}
	cardID := cards[0].(map[string]any)["id"]
	if _, has := cards[0].(map[string]any)["keyCipher"]; has {
		t.Fatal("암호문을 내보냈다")
	}
	// 쓰는 카드는 못 지운다
	if code, body := b.call("DELETE", "/iap/web/billing/cards/"+iapFmt(cardID), token, nil); code != 409 || errCode(body) != "iap_billing_in_use" {
		t.Fatalf("쓰는 카드 삭제 %d %v", code, body)
	}

	// 해지: 만료일까지 이용, 다음 결제 없음, 증적과 해지 접수 고지
	if code, body := b.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": orig}); code != 200 || body["autoRenew"] != false {
		t.Fatalf("해지 %d %v", code, body)
	}
	s3 := b.sub(orig)
	if s3.autoRenew || s3.nextCharge != nil || s3.state != "paid" {
		t.Fatalf("해지 뒤 %+v", s3)
	}
	if n := b.count(`SELECT count(*) FROM iap_consents WHERE user_id=$1 AND kind='cancel'`, user); n != 1 {
		t.Fatalf("해지 증적 %d", n)
	}
	if n := b.count(`SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='cancel_scheduled'`, user); n != 1 {
		t.Fatalf("해지 고지 %d", n)
	}
	if _, me := b.call("GET", "/iap/me", token, nil); !plusIn(me) {
		t.Fatal("해지해도 만료일까지는 이용한다")
	}
	// 해지 취소, 다시 해지
	if code, body := b.call("POST", "/iap/web/billing/resume", token, map[string]any{"originalId": orig}); code != 200 || body["autoRenew"] != true {
		t.Fatalf("해지 취소 %d %v", code, body)
	}
	if s4 := b.sub(orig); !s4.autoRenew || s4.nextCharge == nil {
		t.Fatalf("해지 취소 뒤 %+v", s4)
	}
	b.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": orig})
	// 이제 카드를 지울 수 있다. 공급자 쪽도 지우고, 암호문을 비운다
	if code, _ := b.call("DELETE", "/iap/web/billing/cards/"+iapFmt(cardID), token, nil); code != 204 {
		t.Fatalf("카드 삭제 %d", code)
	}
	if len(b.pg.Deleted) != 1 || b.count(`SELECT count(*) FROM iap_billing_keys WHERE user_id=$1 AND deleted_at IS NOT NULL AND length(key_cipher)=0`, user) != 1 {
		t.Fatalf("카드 삭제 뒤 %v", b.pg.Deleted)
	}
	// 남의 구독은 해지할 수 없다
	other, _ := b.user()
	if code, _ := b.call("POST", "/iap/web/billing/cancel", other, map[string]any{"originalId": orig}); code != 404 {
		t.Fatalf("남의 구독 해지 %d", code)
	}
}

// 갱신이 거절되면 유예 동안 권한을 두고 두 번 더 건다. 다 거절되면 유예가 끝날 때 끝난다
func TestBillingDeclineGraceEnd(t *testing.T) {
	b := newBillEnv(t)
	token, user := b.user()
	if code, body, _ := b.subscribe(token); code != 200 {
		t.Fatalf("구독 %d %v", code, body)
	}
	orig := b.lastOrig()
	declined := &iap.PaymentError{Status: 400, Code: "REJECT_CARD_PAYMENT", Final: true}
	b.pg.Declines = []error{declined, declined, declined}

	for attempt := 1; attempt <= 3; attempt++ {
		b.due(orig)
		b.sweep() // 걸고(거절), 다음 바퀴에 센다
		if st, _, _, _ := b.lastPay(orig); st != "failed" {
			t.Fatalf("%d번째 시도 %s", attempt, st)
		}
		b.sweep()
		s := b.sub(orig)
		if s.retries != attempt || s.state != "paid" || s.grace == nil {
			t.Fatalf("%d번째 거절 뒤 %+v", attempt, s)
		}
		if attempt < 3 && s.nextCharge == nil {
			t.Fatalf("%d번째 거절 뒤 다음 시도가 없다", attempt)
		}
		if attempt == 3 && s.nextCharge != nil {
			t.Fatal("세 번 거절된 뒤에도 또 건다")
		}
	}
	if _, me := b.call("GET", "/iap/me", token, nil); !plusIn(me) {
		t.Fatal("유예 중에는 이용한다")
	}
	if n := b.count(`SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='payment_failed'`, user); n != 1 {
		t.Fatalf("결제 실패 고지는 한 번 %d", n)
	}
	// 유예가 끝난다
	if _, err := b.db.Exec(b.ctx, `UPDATE iap_subscriptions SET expires_at=now()-interval '4 days', grace_until=now()-interval '1 second' WHERE route='toss' AND original_id=$1`, orig); err != nil {
		t.Fatal(err)
	}
	b.sweep()
	if s := b.sub(orig); s.state != "inactive" || s.autoRenew {
		t.Fatalf("유예 끝 %+v", s)
	}
	if _, me := b.call("GET", "/iap/me", token, nil); plusIn(me) {
		t.Fatal("유예가 끝나면 권한이 없다")
	}
	if b.pg.Calls["ChargeBillingKey"] != 4 {
		t.Fatalf("청구 %d번(첫 회차 + 세 번)", b.pg.Calls["ChargeBillingKey"])
	}
}

// 카드 정지 같은 거절은 다시 걸지 않는다. 다시 시도해서 되살아나면 유예가 풀린다
func TestBillingPermanentAndRecover(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	_, _, orig := b.subscribe(token)
	b.pg.Declines = []error{&iap.PaymentError{Status: 400, Code: "INVALID_STOPPED_CARD", Final: true, Permanent: true}}
	b.due(orig)
	b.sweep()
	b.sweep()
	if _, ps, _, _ := b.lastPay(orig); ps != "permanent:INVALID_STOPPED_CARD" {
		t.Fatalf("영구 거절 표시 %q", ps)
	}
	if s := b.sub(orig); s.nextCharge != nil || s.grace == nil {
		t.Fatalf("영구 거절 뒤 %+v", s)
	}
	// 사용자가 해지 취소(자동 갱신 다시 켜기)로 다시 걸게 할 수 있다: 이번에는 된다
	b.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": orig})
	b.call("POST", "/iap/web/billing/resume", token, map[string]any{"originalId": orig})
	if s := b.sub(orig); s.nextCharge == nil || s.retries != 1 {
		t.Fatalf("해지 취소 뒤 %+v", s)
	}
	b.due(orig)
	b.sweep()
	if s := b.sub(orig); s.grace != nil || s.retries != 0 || s.ledgerLines != 2 || s.cycle != 3 {
		t.Fatalf("되살아난 뒤 %+v", s)
	}
}

// 갱신 결과를 모르면 다시 걸지 않고 대조가 주문 번호로 닫는다(토스 자동결제는 웹훅이 없다)
func TestBillingUnknownThenReconcile(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	_, _, orig := b.subscribe(token)
	b.pg.Declines = []error{iap.ErrPaymentUnknown}
	b.due(orig)
	b.sweep()
	if st, _, _, _ := b.lastPay(orig); st != "unknown" {
		t.Fatalf("결과 모름 %s", st)
	}
	b.due(orig)
	b.sweep()
	if b.pg.Calls["ChargeBillingKey"] != 2 {
		t.Fatalf("결과를 모르는데 또 걸었다: %d", b.pg.Calls["ChargeBillingKey"])
	}
	if _, err := b.db.Exec(b.ctx, `UPDATE iap_payments SET check_after=now() WHERE subscription_id=$1 AND state='unknown'`, orig); err != nil {
		t.Fatal(err)
	}
	b.sweep()
	if st, _, _, _ := b.lastPay(orig); st != "paid" {
		t.Fatalf("대조 뒤 %s", st)
	}
	if s := b.sub(orig); s.cycle != 3 || s.ledgerLines != 2 {
		t.Fatalf("대조 뒤 구독 %+v", s)
	}
}

// 첫 회차가 거절되면 구독을 열지 않고 다시 걸지 않는다
func TestBillingFirstChargeDeclined(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	b.pg.Declines = []error{&iap.PaymentError{Status: 400, Code: "REJECT_CARD_PAYMENT", Final: true}}
	code, body, orig := b.subscribe(token)
	if code != 402 || errCode(body) != "iap_payment_failed" {
		t.Fatalf("첫 회차 거절 %d %v", code, body)
	}
	b.sweep()
	b.sweep()
	if s := b.sub(orig); s.state != "inactive" || s.autoRenew || s.nextCharge != nil || s.ledgerLines != 0 {
		t.Fatalf("첫 회차 거절 뒤 %+v", s)
	}
	if b.pg.Calls["ChargeBillingKey"] != 1 {
		t.Fatal("거절된 첫 회차를 다시 걸었다")
	}
	// 등록한 카드로 다시 구독할 수 있다
	_, list := b.call("GET", "/iap/web/billing", token, nil)
	card := list["cards"].([]any)[0].(map[string]any)["id"]
	code, body = b.call("POST", "/iap/web/billing/confirm", token, map[string]any{"route": "toss", "productId": b.product, "billingKeyId": card, "termsVersion": "2026-12"})
	if code != 200 || !plusIn(body) {
		t.Fatalf("등록한 카드로 다시 %d %v", code, body)
	}
}

// 지금 회차를 전액 환불하면 구독이 끝난다
func TestBillingRefundRevokes(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	_, _, orig := b.subscribe(token)
	_, _, key, id := b.lastPay(orig)
	if _, err := b.pg.Cancel(b.ctx, iap.CancelRequest{ProviderKey: key, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	got, _ := b.pg.Get(b.ctx, key)
	if _, err := b.srv.iapPayApply(b.ctx, id, got); err != nil {
		t.Fatal(err)
	}
	if s := b.sub(orig); s.state != "revoked" || s.autoRenew || s.nextCharge != nil {
		t.Fatalf("환불 뒤 %+v", s)
	}
	if _, me := b.call("GET", "/iap/me", token, nil); plusIn(me) {
		t.Fatal("환불하면 권한이 없다")
	}
}

func TestBillingGuards(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	// 남의 고객 참조로 등록한 카드를 붙이지 않는다
	code, body := b.call("POST", "/iap/web/billing/confirm", token, map[string]any{"route": "toss", "productId": b.product,
		"customerRef": "ck_someone_else_aaaaaaaaaaaaaaa", "params": map[string]string{"authKey": "a"}, "termsVersion": "1"})
	if code != 400 || errCode(body) != "iap_billing_customer" {
		t.Fatalf("남의 고객 참조 %d %v", code, body)
	}
	// 약관 판이 없으면 받지 않는다
	if code, _ := b.call("POST", "/iap/web/billing/confirm", token, map[string]any{"route": "toss", "productId": b.product}); code != 400 {
		t.Fatalf("약관 없음 %d", code)
	}
	// 한 번 사는 상품은 구독으로 열 수 없다
	if code, _ := b.call("POST", "/iap/web/billing/start", token, map[string]any{"route": "toss", "productId": b.oneTime}); code == 200 {
		t.Fatal("한 번 사는 상품으로 구독을 열었다")
	}
	// 키가 없으면 정기 결제가 꺼져 있다
	b.srv.BillingKeyID = ""
	if code, body := b.call("POST", "/iap/web/billing/start", token, map[string]any{"route": "toss", "productId": b.product}); code != 404 || errCode(body) != "iap_billing_off" {
		t.Fatalf("키 없음 %d %v", code, body)
	}
	// 동의 기록
	b.srv.BillingKeyID = "k1"
	if code, _ := b.call("POST", "/iap/web/consents", token, map[string]any{"kind": "withdrawal", "version": "v1", "ref": "x"}); code != 201 {
		t.Fatalf("동의 기록 %d", code)
	}
	if code, _ := b.call("POST", "/iap/web/consents", token, map[string]any{"kind": "marketing", "version": "v1"}); code != 400 {
		t.Fatalf("모르는 동의 %d", code)
	}
}

func TestBillingSeal(t *testing.T) {
	s := &Kit{BillingKeys: map[string][]byte{"old": bytes.Repeat([]byte{1}, 32), "new": bytes.Repeat([]byte{2}, 32)}, BillingKeyID: "old"}
	sealed, id, err := s.billSeal("toss", "ck_a", "bk_secret")
	if err != nil || id != "old" || bytes.Contains(sealed, []byte("bk_secret")) {
		t.Fatalf("잠그기 %v %s", err, id)
	}
	s.BillingKeyID = "new" // 키를 바꿔도 옛 키로 잠근 줄을 읽는다
	if got, err := s.billOpen("toss", "ck_a", sealed, id); err != nil || got != "bk_secret" {
		t.Fatalf("풀기 %q %v", got, err)
	}
	if _, err := s.billOpen("toss", "ck_b", sealed, id); err == nil {
		t.Fatal("다른 고객 줄로 옮긴 암호문이 풀렸다")
	}
	delete(s.BillingKeys, "old")
	if _, err := s.billOpen("toss", "ck_a", sealed, id); err == nil {
		t.Fatal("없는 키로 풀렸다")
	}
	ref := s.billCustomerRef("toss", intUser(42))
	if len(ref) < 22 || ref != s.billCustomerRef("toss", intUser(42)) || ref == s.billCustomerRef("toss", intUser(43)) {
		t.Fatalf("고객 참조 %q", ref)
	}

	k1, k2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)), base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32))
	t.Setenv("IAP_BILLING_KEYS", "b:"+k2+", a:"+k1)
	keys, cur, err := BillingKeysFromEnv()
	if err != nil || cur != "b" || len(keys) != 2 {
		t.Fatalf("환경 변수 %v %s %d", err, cur, len(keys))
	}
	t.Setenv("IAP_BILLING_KEYS", "a:"+base64.StdEncoding.EncodeToString([]byte("short")))
	if _, _, err := BillingKeysFromEnv(); err == nil {
		t.Fatal("짧은 키를 받았다")
	}
}

func iapFmt(v any) string { return fmt.Sprint(int64(v.(float64))) }

// 회차를 두 곳(확인 응답과 정기 처리)이 함께 걸어도 한 번만 나간다. 첫 회차를 모르는 동안 새 구독을 열지 않는다
func TestBillingNoDoubleCharge(t *testing.T) {
	b := newBillEnv(t)
	token, _ := b.user()
	_, _, orig := b.subscribe(token)
	b.due(orig)
	first, err := b.srv.iapBillCharge(b.ctx, "toss", orig)
	if err != nil || first.State != "paid" {
		t.Fatalf("첫 청구 %v %v", first.State, err)
	}
	again, err := b.srv.iapBillCharge(b.ctx, "toss", orig) // 목록을 먼저 읽은 다른 쪽이 늦게 부른 경우
	if err != nil || again.State != "paid" || again.Row.ID != first.Row.ID {
		t.Fatalf("두 번째 청구 %v %v", again.State, err)
	}
	if b.pg.Calls["ChargeBillingKey"] != 2 {
		t.Fatalf("청구 %d번(첫 회차 + 갱신 한 번)", b.pg.Calls["ChargeBillingKey"])
	}

	other, _ := b.user()
	b.pg.Declines = []error{iap.ErrPaymentUnknown}
	if code, body, _ := b.subscribe(other); code != 202 || body["status"] != "pending" {
		t.Fatalf("결과 모름 %d %v", code, body)
	}
	if code, body := b.call("POST", "/iap/web/billing/start", other, map[string]any{"route": "toss", "productId": b.product}); code != 409 || errCode(body) != "iap_payment_in_progress" {
		t.Fatalf("첫 회차를 모르는데 새로 열었다 %d %v", code, body)
	}
}
