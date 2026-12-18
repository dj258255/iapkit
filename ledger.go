package iapkit

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// 원장을 앱의 트랜잭션에서 읽는 함수들이다. 지급과 "같은 트랜잭션"이 필요한 앱 로직(쓰면 줄어드는 잔액 등)에 쓴다.
//
// 키트는 지급 때 앱 코드를 부르지 않는다(지급·환불·환불 되돌림·상한 넘김 경로마다 정확히 한 번 부르기가 어렵고,
// 앱 코드가 느리면 결제 트랜잭션이 잠금을 오래 쥔다). 대신 앱이 자기 트랜잭션을 여기에 넘긴다:
//
//	tx 시작 → kit.LockUser(tx, user) → kit.Units(tx, user, target) → 앱 테이블 읽고 쓰기 → 커밋
//
// 앱은 산 수량의 사본을 두지 않는다. 자기 테이블에는 "쓴 양"만 적고 잔액은 Units − 쓴 양으로 계산한다.
// 환불되면 Units가 줄어든다. 키트의 지급·환불도 같은 사용자 줄을 잠그므로 앱의 쓰기와 차례로 일어난다.
//
// 잠금 순서: 사용자 줄(LockUser)을 가장 먼저 잡는다. 앱의 다른 줄을 먼저 잠근 뒤 LockUser를 부르면
// 키트의 트랜잭션과 서로 기다리는 교착이 날 수 있다. 기다리는 시간은 트랜잭션의 lock_timeout을 따른다(키트 안은 5초).

// LockUser는 키트가 지급·환불 때 잡는 것과 같은 사용자 줄 잠금을 앱의 트랜잭션에서 잡는다(FOR NO KEY UPDATE).
// 커밋하거나 되돌릴 때 풀린다. 그런 사용자가 없으면 pgx.ErrNoRows다.
//
// user는 사용자 테이블의 ID 칸 종류에 맞춘다: BIGINT(기본)이면 int64, UUID이면 string 또는 uuid.UUID. 종류가 다르면 오류다.
func (s *Kit) LockUser(ctx context.Context, tx pgx.Tx, user any) error {
	u, err := s.userOf(user)
	if err != nil {
		return err
	}
	return s.iapLockUser(ctx, tx, u)
}

// Units는 그 대상에서 사용자가 산 수량의 합이다. 환불된 거래와 상한을 넘게 산 거래는 세지 않는다.
// 대상이 없는 상품은 target에 빈 문자열을 준다. 샌드박스 거래는 키트가 샌드박스를 허용할 때만 센다.
// 합계가 그사이 바뀌지 않게 하려면 같은 트랜잭션에서 LockUser를 먼저 부른다.
func (s *Kit) Units(ctx context.Context, tx pgx.Tx, user any, target string) (int, error) {
	u, err := s.userOf(user)
	if err != nil {
		return 0, err
	}
	return iapTargetPaid(ctx, tx, u, target, s.IAPSandbox)
}

// Entitlements는 지금 유효한 구독과 운영자 지급(grants.go)이 주는 권한 이름 목록이다(GET /iap/me의 entitlements와 같다).
// 서버에서 기능을 막을 때 쓴다. 앱이 보낸 값이 아니라 원장을 본다.
func (s *Kit) Entitlements(ctx context.Context, user any) ([]string, error) {
	u, err := s.userOf(user)
	if err != nil {
		return nil, err
	}
	list, _, err := iapEntitlements(ctx, s.DB, u, s.IAPSandbox, s.IAPRules.Cap)
	return list, err
}
