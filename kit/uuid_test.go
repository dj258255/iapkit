package iapkit

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/google/uuid"
)

// UUID 사용자 테이블(users(id UUID))에 붙인 시험 환경이다. 스키마를 따로 만들어 그 안의 users가 UUID 칸을 가진다.
// 로그인 토큰은 "u<UUID>"이고 AuthID가 UUID 글자를 그대로 준다.
func newUUIDEnv(t *testing.T) *iapEnv {
	t.Helper()
	ctx, db := iapSchemaDB(t, "uuid")
	if _, err := db.Exec(ctx, "CREATE TABLE users (id UUID PRIMARY KEY DEFAULT gen_random_uuid())"); err != nil {
		t.Fatal(err)
	}
	opt := WithUsers(Users{IDType: "UUID"})
	if err := Migrate(ctx, db, opt, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
	e := newIAPEnvOn(t, ctx, db, opt)
	e.srv.Auth = nil
	e.srv.AuthID = func(w http.ResponseWriter, r *http.Request) (any, bool) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer u")
		if !ok {
			fail(w, unauthorized)
			return nil, false
		}
		return raw, true
	}
	return e
}

// uuidUser는 UUID 유저를 하나 만들고 로그인 토큰과 번호를 돌려준다.
func (e *iapEnv) uuidUser() (token, id string) {
	e.t.Helper()
	if err := e.db.QueryRow(e.ctx, "INSERT INTO users DEFAULT VALUES RETURNING id::text").Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return "u" + id, id
}

// 키트 테이블의 user_id 칸 타입이 설정을 따른다: 기본은 bigint, UUID 설정이면 uuid. 6개 테이블 모두
func TestMigrateUserIDColumnType(t *testing.T) {
	check := func(name string, e *iapEnv, want string) {
		t.Helper()
		rows, err := e.db.Query(e.ctx, `SELECT table_name, data_type FROM information_schema.columns
			WHERE table_schema=current_schema() AND column_name='user_id' AND table_name LIKE 'iap\_%' ORDER BY table_name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var table, typ string
			if err = rows.Scan(&table, &typ); err != nil {
				t.Fatal(err)
			}
			if table == "iap_events" { // 외래 키 없는 글자 칸(015). 설정과 상관없다
				if typ != "text" {
					t.Errorf("%s: iap_events.user_id가 %s, text여야 한다", name, typ)
				}
				continue
			}
			if typ != want {
				t.Errorf("%s: %s.user_id가 %s, %s여야 한다", name, table, typ, want)
			}
			n++
		}
		if n != 10 { // 019가 셋, 020이 하나를 더함
			t.Errorf("%s: user_id 칸 %d개, 10개여야 한다", name, n)
		}
	}
	check("기본", newIAPEnv(t), "bigint")
	check("UUID", newUUIDEnv(t), "uuid")
}

// 번호의 종류가 사용자 테이블과 맞지 않으면 받지 않는다(엉뚱한 사용자에게 지급하지 않게)
func TestUserOfKinds(t *testing.T) {
	id := uuid.New()
	bigint, _ := buildUsers(Users{})
	uuidCfg, _ := buildUsers(Users{IDType: "uuid"}) // 대소문자 무관
	for _, c := range []struct {
		cfg  *usersSQL
		in   any
		want userID
		ok   bool
	}{
		{bigint, int64(7), intUser(7), true},
		{bigint, 7, intUser(7), true},
		{bigint, int32(7), intUser(7), true},
		{bigint, id.String(), userID{}, false},
		{bigint, id, userID{}, false},
		{bigint, nil, userID{}, false},
		{bigint, "7", userID{}, false},
		{uuidCfg, id.String(), uuidUser(id), true},
		{uuidCfg, strings.ToUpper(id.String()), uuidUser(id), true},
		{uuidCfg, id, uuidUser(id), true},
		{uuidCfg, int64(7), userID{}, false},
		{uuidCfg, "not-a-uuid", userID{}, false},
		{uuidCfg, "", userID{}, false},
		{uuidCfg, nil, userID{}, false},
	} {
		got, err := c.cfg.userOf(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("userOf(%v %T) = %v, %v", c.in, c.in, got, err)
		}
	}
	if _, err := buildUsers(Users{IDType: "int"}); err == nil {
		t.Error("모르는 IDType을 받음")
	}
	if got := intUser(0); got.none() {
		t.Error("정수 0은 없음이 아니다")
	}
	if !(userID{}).none() {
		t.Error("0값은 없음이다")
	}
}

// 번호 종류가 틀린 로그인 결과는 500이다. 지급도 기록도 없다
func TestAuthKindMismatch(t *testing.T) {
	e := newUUIDEnv(t)
	token, id := e.uuidUser()
	e.srv.AuthID = func(w http.ResponseWriter, r *http.Request) (any, bool) { return int64(1), true }
	if code, body := e.call("GET", "/iap/me", token, nil); code != 500 {
		t.Fatalf("UUID 테이블에 int64 번호: %d %v", code, body)
	}
	e.srv.AuthID = nil
	e.srv.Auth = func(w http.ResponseWriter, r *http.Request) (int64, bool) { return 1, true }
	if code, body := e.call("GET", "/iap/me", token, nil); code != 500 {
		t.Fatalf("UUID 테이블에 Auth(int64): %d %v", code, body)
	}
	e.srv.Auth = nil
	if code, body := e.call("GET", "/iap/me", token, nil); code != 401 {
		t.Fatalf("로그인 함수 없음: %d %v", code, body)
	}
	// 기본(BIGINT) 키트에 UUID 글자
	b := newIAPEnv(t)
	b.srv.AuthID = func(w http.ResponseWriter, r *http.Request) (any, bool) { return id, true }
	if code, body := b.call("GET", "/iap/me", "x", nil); code != 500 {
		t.Fatalf("BIGINT 테이블에 UUID 번호: %d %v", code, body)
	}
	// Auth(int64)만 쓰는 기본 키트는 그대로 돈다
	bt, _ := b.user()
	b.srv.AuthID = nil
	if code, body := b.call("GET", "/iap/me", bt, nil); code != 200 {
		t.Fatalf("기본 키트: %d %v", code, body)
	}
}

// 한 번 사는 상품: 계정 연결 값 → 제출 → 지급 → 같은 거래 다시 제출 → 환불 회수 → 되돌림
func TestUUIDOneTimeSubmitGrantRefund(t *testing.T) {
	e := newUUIDEnv(t)
	token, id := e.uuidUser()
	account := e.oneTimeToken(token, 2026)
	tok := iapTestID(t, "tok")
	p := e.oneTimePurchase(tok, account)
	e.google.Purchases[tok] = p

	code, body := e.submit(token, "google", e.oneTime, tok, false)
	if code != 200 || body["status"] != "granted" || unitsIn(body, 2026) != 2 {
		t.Fatalf("지급: %d %v", code, body)
	}
	var owner string
	if err := e.db.QueryRow(e.ctx, "SELECT user_id::text FROM iap_purchases WHERE route='google' AND transaction_id=$1", tok).Scan(&owner); err != nil || owner != id {
		t.Fatalf("원장의 주인 %q(기대 %q): %v", owner, id, err)
	}
	// 같은 거래를 다시 내면 더 주지 않는다(중복 제출)
	if code, body = e.submit(token, "google", e.oneTime, tok, false); code != 200 || body["status"] != "already" || unitsIn(body, 2026) != 2 {
		t.Fatalf("다시 제출: %d %v", code, body)
	}
	// 다른 UUID 유저는 가져가지 못한다
	thief, _ := e.uuidUser()
	if code, body = e.submit(thief, "google", e.oneTime, tok, true); code != 409 || errCode(body) != "iap_other_account" {
		t.Fatalf("남의 구매: %d %v", code, body)
	}
	// 앱 쪽 API: 문자열, uuid.UUID 둘 다 받고 종류가 틀리면 오류
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	parsed := uuid.MustParse(id)
	for _, who := range []any{id, parsed} {
		if err = e.srv.LockUser(e.ctx, tx, who); err != nil {
			t.Fatalf("LockUser(%T): %v", who, err)
		}
		if n, err := e.srv.Units(e.ctx, tx, who, "2026"); err != nil || n != 2 {
			t.Fatalf("Units(%T)=%d %v", who, n, err)
		}
		if _, err = e.srv.Entitlements(e.ctx, who); err != nil {
			t.Fatalf("Entitlements(%T): %v", who, err)
		}
	}
	if err = e.srv.LockUser(e.ctx, tx, int64(1)); err == nil {
		t.Fatal("UUID 테이블에 int64로 LockUser가 통과함")
	}
	tx.Rollback(e.ctx)
	// 없는 유저의 잠금은 ErrNoRows 계열 오류다(조용히 통과하지 않는다)
	tx2, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(e.ctx)
	if err = e.srv.LockUser(e.ctx, tx2, uuid.NewString()); err == nil {
		t.Fatal("없는 유저의 잠금이 통과함")
	}
	tx2.Rollback(e.ctx)

	// 환불 회수 → 칸이 빠진다 → 되돌림이면 다시 센다
	key := iapTransactionKey(iap.KindProduct, p)
	if changed, _, err := e.srv.iapApplyPurchaseState(e.ctx, iap.RouteGoogle, key, iap.StateRevoked, time.Now().UTC(), 0); err != nil || !changed {
		t.Fatalf("환불 반영: %v %v", changed, err)
	}
	if unitsIn(e.me(token), 2026) != 0 {
		t.Fatalf("환불 뒤 칸: %v", e.me(token)["unitsByTarget"])
	}
	// 구글은 환불 표시를 되살리지 않는다(기존 규칙). 애플은 거래마다 환불 여부를 알려 주므로 환불과 되돌림이 모두 반영된다
	txn := iapTestID(t, "atxn")
	ap := e.oneTimePurchase(txn, e.oneTimeToken(token, 2026))
	ap.Route, ap.TransactionID, ap.Acknowledged = iap.RouteApple, txn, true
	e.apple.Purchases[txn] = ap
	if code, body := e.submit(token, "apple", e.oneTime, txn, false); code != 200 || unitsIn(body, 2026) != 2 {
		t.Fatalf("애플 지급: %d %v", code, body)
	}
	ap.State = iap.StateRevoked
	e.apple.Purchases[txn] = ap
	e.notify("apple", iap.Notice{ID: iapTestID(t, "r2"), Type: "REFUND", Target: &iap.Ref{Kind: iap.KindProduct, ID: txn}}, "")
	e.sweep()
	if unitsIn(e.me(token), 2026) != 0 {
		t.Fatalf("애플 환불 뒤 칸: %v", e.me(token)["unitsByTarget"])
	}
	ap.State = iap.StatePaid
	e.apple.Purchases[txn] = ap
	e.notify("apple", iap.Notice{ID: iapTestID(t, "r3"), Type: "REFUND_REVERSED", Target: &iap.Ref{Kind: iap.KindProduct, ID: txn}}, "")
	e.sweep()
	if unitsIn(e.me(token), 2026) != 2 {
		t.Fatalf("애플 환불 되돌림 뒤 칸: %v", e.me(token)["unitsByTarget"])
	}
	// 구독 환불
	orig, stxn := iapTestID(t, "orig"), iapTestID(t, "stxn")
	e.apple.Purchases[stxn] = e.subscription(orig, stxn, e.accountToken(token), time.Now().Add(time.Hour))
	if code, body := e.submit(token, "apple", e.plus, stxn, false); code != 200 || !plusIn(body) {
		t.Fatalf("구독 지급: %d %v", code, body)
	}
	sp := e.apple.Purchases[stxn]
	sp.State = iap.StateRevoked
	e.apple.Purchases[stxn] = sp
	e.notify("apple", iap.Notice{ID: iapTestID(t, "r4"), Type: "REFUND", Target: &iap.Ref{Kind: iap.KindSubscription, ID: stxn}, OriginalID: orig}, "")
	e.sweep()
	if plusIn(e.me(token)) {
		t.Fatal("환불된 구독에 권한이 남음")
	}
}

// 상한을 넘은 거래: 제출한 유저의 UUID로 개수를 세고 넘으면 주지 않는다(over_cap)
func TestUUIDOverCap(t *testing.T) {
	e := newUUIDEnv(t)
	token, _ := e.uuidUser()
	for i := 0; i < 2; i++ {
		tok := iapTestID(t, fmt.Sprintf("cap%d", i))
		e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
		code, body := e.submit(token, "google", e.oneTime, tok, false)
		if code != 200 {
			t.Fatalf("%d번째: %d %v", i, code, body)
		}
		if i == 1 && (body["overCap"] != true || unitsIn(body, 2026) != 2) {
			t.Fatalf("상한(3칸)을 넘은 둘째 거래(2칸씩)가 그대로 지급됨: %v", body)
		}
	}
}

// 구독: 지급, 같은 거래 다시 제출, 구매 복원으로 다른 계정에 옮김(이전 주인 UUID를 읽음), 알림이 먼저 온 경우
func TestUUIDSubscription(t *testing.T) {
	e := newUUIDEnv(t)
	a, _ := e.uuidUser()
	b, _ := e.uuidUser()
	accountA := e.accountToken(a)
	e.accountToken(b)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, accountA, time.Now().Add(time.Hour))

	if code, body := e.submit(a, "apple", e.plus, txn, false); code != 200 || body["status"] != "granted" || !plusIn(body) {
		t.Fatalf("구독 지급: %d %v", code, body)
	}
	if code, body := e.submit(a, "apple", e.plus, txn, false); code != 200 || body["status"] != "already" {
		t.Fatalf("다시 제출: %d %v", code, body)
	}
	if code, body := e.submit(b, "apple", e.plus, txn, false); code != 409 || errCode(body) != "iap_other_account" {
		t.Fatalf("남의 구독: %d %v", code, body)
	}
	if code, body := e.submit(b, "apple", e.plus, txn, true); code != 200 || !plusIn(body) {
		t.Fatalf("복원: %d %v", code, body)
	}
	if plusIn(e.me(a)) || !plusIn(e.me(b)) {
		t.Fatalf("옮긴 뒤 권한: a=%v b=%v", plusIn(e.me(a)), plusIn(e.me(b)))
	}
	// 알림이 와도 옮겨진 주인이 유지된다
	e.notify("apple", subNotice(iapTestID(t, "n"), txn, orig), "")
	e.sweep()
	if plusIn(e.me(a)) || !plusIn(e.me(b)) {
		t.Fatalf("알림 뒤 주인이 바뀜: a=%v b=%v", plusIn(e.me(a)), plusIn(e.me(b)))
	}

	// 앱이 제출하기 전에 알림이 먼저 오면 계정 연결 값으로 주인을 찾아 지급한다
	c, _ := e.uuidUser()
	accountC := e.accountToken(c)
	subTok := iapTestID(t, "subtok")
	sub := e.subscription(subTok, iapTestID(t, "GPA"), accountC, time.Now().Add(time.Hour))
	sub.Route, sub.Acknowledged = iap.RouteGoogle, false
	e.google.Purchases[subTok] = sub
	e.notify("google", subNotice(iapTestID(t, "n1"), subTok, subTok), "Bearer pubsub")
	// 주인을 모르는 구독(계정 연결 값이 없다): 만들지 않는다
	lost := iapTestID(t, "lost")
	lostSub := e.subscription(lost, iapTestID(t, "GPA"), "", time.Now().Add(time.Hour))
	lostSub.Route = iap.RouteGoogle
	e.google.Purchases[lost] = lostSub
	e.notify("google", subNotice(iapTestID(t, "n2"), lost, lost), "Bearer pubsub")
	e.sweep()
	if !plusIn(e.me(c)) {
		t.Fatal("알림만으로 지급되지 않음")
	}
	var n int
	if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_subscriptions WHERE original_id=$1", lost).Scan(&n); err != nil || n != 0 {
		t.Fatalf("주인 모르는 구독 줄이 생김: %d %v", n, err)
	}
}

// 스토어 환불 알림(구글 한 번 사는 상품)이 UUID 주인의 칸을 회수한다
func TestUUIDNotifyRefund(t *testing.T) {
	e := newUUIDEnv(t)
	token, _ := e.uuidUser()
	tok := iapTestID(t, "tok")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	e.notify("google", iap.Notice{ID: iapTestID(t, "r"), Type: "voided/2", Voided: true, OrderID: "GPA.x", Target: &iap.Ref{Kind: iap.KindProduct, ID: tok}}, "Bearer pubsub")
	e.sweep()
	if unitsIn(e.me(token), 2026) != 0 {
		t.Fatalf("환불 알림 뒤 칸: %v", e.me(token)["unitsByTarget"])
	}
	// 환불 고지가 그 유저에게 쓰였다(user_id가 UUID로 들어감)
	var n int
	if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_notices WHERE kind='product_refunded' AND user_id IS NOT NULL").Scan(&n); err != nil || n != 1 {
		t.Fatalf("환불 고지 %d %v", n, err)
	}
}

// 주인 없는 거래(결제한 계정이 탈퇴): UUID 테이블에서도 "주인 없음"(NULL)으로 다뤄져 낸 사람에게 주지 않고 환불한다.
// 알림이 먼저 온 거래의 주인 모름도 같다
func TestUUIDOwnerGone(t *testing.T) {
	e := newUUIDEnv(t)
	for _, route := range []string{"google", "apple"} {
		payer, payerID := e.uuidUser()
		other, _ := e.uuidUser()
		id := iapTestID(t, "gone-"+route)
		p := e.oneTimePurchase(id, e.oneTimeToken(payer, 2026))
		if route == "google" {
			e.google.Purchases[id] = p
		} else {
			p.Route = iap.RouteApple
			e.apple.Purchases[id] = p
		}
		if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", payerID); err != nil {
			t.Fatal(err)
		}
		code, body := e.submit(other, route, e.oneTime, id, false)
		if code != 409 || errCode(body) != "iap_owner_gone" {
			t.Fatalf("%s 주인 없는 한 번 사는 상품: %d %v", route, code, body)
		}
		var owner *string
		var requested bool
		if err := e.db.QueryRow(e.ctx, "SELECT user_id::text, refund_requested_at IS NOT NULL FROM iap_purchases WHERE transaction_id IN ($1, $2)", id, p.TransactionID).Scan(&owner, &requested); err != nil {
			t.Fatalf("%s 원장에 없음: %v", route, err)
		}
		if owner != nil {
			t.Fatalf("%s 주인이 생김: %s", route, *owner)
		}
		if requested != (route == "google") || iapTestHas(e.google.Refunded, p.TransactionID) != (route == "google") {
			t.Fatalf("%s 환불 요청 %v, 구글 환불 %v", route, requested, e.google.Refunded)
		}
		if _, me := e.call("GET", "/iap/me", other, nil); unitsIn(me, 2026) != 0 {
			t.Fatalf("%s 낸 계정에 칸이 생김: %v", route, me)
		}
		before := len(e.google.Refunded)
		if code, body := e.submit(other, route, e.oneTime, id, false); code != 409 || errCode(body) != "iap_owner_gone" || len(e.google.Refunded) != before {
			t.Fatalf("%s 다시 제출: %d %v 환불 %d→%d", route, code, body, before, len(e.google.Refunded))
		}
	}
	// 주인이 탈퇴한 구독 줄: 알림이 와도 옛 주인에게 알림을 쓰지 않고 줄은 주인 없음(NULL)으로 남는다
	a, aID := e.uuidUser()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(a), time.Now().Add(time.Hour))
	if code, body := e.submit(a, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("구독 지급: %d %v", code, body)
	}
	if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", aID); err != nil {
		t.Fatal(err)
	}
	e.notify("apple", subNotice(iapTestID(t, "n"), txn, orig), "")
	e.sweep()
	var subOwner *string
	if err := e.db.QueryRow(e.ctx, "SELECT user_id::text FROM iap_subscriptions WHERE original_id=$1", orig).Scan(&subOwner); err != nil || subOwner != nil {
		t.Fatalf("탈퇴한 주인의 구독 줄: %v %v", subOwner, err)
	}
}

// 운영자 조회: UUID 번호를 주소로 받고, 응답의 userId는 글자다. 정수 모양이나 모양이 틀린 번호는 400
func TestUUIDAdmin(t *testing.T) {
	e := newUUIDEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	token, id := e.uuidUser()
	tok := iapTestID(t, "tok")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	code, out, raw := e.admin("GET", "/admin/iap/users/"+id, "test-admin-token")
	purchases, _ := out["purchases"].([]any)
	if code != 200 || out["userId"] != id || len(purchases) != 1 {
		t.Fatalf("사용자 조회: %d %s", code, raw)
	}
	for _, bad := range []string{"1", "not-a-uuid", strings.ReplaceAll(id, "-", "")} {
		if code, _, _ := e.admin("GET", "/admin/iap/users/"+bad, "test-admin-token"); code != 400 {
			t.Errorf("%q: %d, 400이어야 한다", bad, code)
		}
	}
	// 주문 번호 조회의 userId도 글자
	code, out, raw = e.admin("GET", "/admin/iap/lookup?order="+tok, "test-admin-token")
	matches, _ := out["matches"].([]any)
	if code != 200 || len(matches) != 1 {
		t.Fatalf("주문 조회: %d %s", code, raw)
	}
	if m := matches[0].(map[string]any); m["userId"] != id || m["linked"] != true {
		t.Fatalf("주문 조회 줄: %v", m)
	}
	// 정수 테이블의 운영자 조회는 그대로다(숫자 번호, 0 이하는 400)
	b := newIAPEnv(t)
	_, bid := b.user()
	if code, out, _ := b.admin("GET", fmt.Sprintf("/admin/iap/users/%d", bid), "test-admin-token"); code != 200 || out["userId"] != float64(bid) {
		t.Fatalf("정수 번호 조회: %d %v", code, out)
	}
	for _, bad := range []string{"0", "-1", id} {
		if code, _, _ := b.admin("GET", "/admin/iap/users/"+bad, "test-admin-token"); code != 400 {
			t.Errorf("정수 테이블에 %q: %d, 400이어야 한다", bad, code)
		}
	}
}

// 사용자 번호를 받는 모든 곳을 한 번씩 지난다: 결제 의도 → 계정 연결 값 → 목록(거래, 고지)
func TestUUIDIntentAndLists(t *testing.T) {
	e := newUUIDEnv(t)
	token, _ := e.uuidUser()
	code, body := e.call("POST", "/iap/intent", token, map[string]any{"target": "2026"})
	if code != 200 || body["token"] == "" || body["reservation"] == nil {
		t.Fatalf("결제 의도: %d %v", code, body)
	}
	e.release(token, body)
	tok := iapTestID(t, "tok")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body = e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	if code, body = e.call("GET", "/iap/purchases", token, nil); code != 200 {
		t.Fatalf("거래 목록: %d %v", code, body)
	}
	if list, _ := body["purchases"].([]any); len(list) != 1 {
		t.Fatalf("거래 목록: %v", body)
	}
	if code, body = e.call("GET", "/iap/notices", token, nil); code != 200 {
		t.Fatalf("고지 목록: %d %v", code, body)
	}
	if code, body = e.call("POST", "/iap/notices/read", token, map[string]any{"all": true}); code != 200 || body["unread"] != float64(0) {
		t.Fatalf("고지 읽음: %d %v", code, body)
	}
}
