// Flutter판 test/iap_kit_test.dart의 첫 묶음(권한·문구·거래 끝내기)과 같은 항목.
import { describe, expect, test } from 'vitest';
import { createIap, defaultMessages, defaultMessagesEn, iapCachedEntitlementsValid, iapShouldFinish, iapStatusLabel, parseSubscription, type IapSubscription } from '../src';
import { harness, memoryStorage } from './helpers';

const noStore = () => {
  throw new Error('스토어를 만들면 안 된다');
};
const make = (messages?: Record<string, string>, now?: () => Date) =>
  createIap({ enabled: true, api: async () => null, storage: memoryStorage(), store: noStore, messages }, { now });

describe('기본 문구의 언어', () => {
  test('한국어·영어 묶음의 키가 같다', () => {
    expect(Object.keys(defaultMessagesEn).sort()).toEqual(Object.keys(defaultMessages).sort());
    expect(Object.values(defaultMessagesEn).every((v) => v.length > 0)).toBe(true);
  });

  test('locale로 고른다. 기본은 한국어, 앱의 messages가 먼저, 모르는 값은 한국어', () => {
    const { kit } = make();
    expect(kit.text('restored')).toBe(defaultMessages.restored);
    kit.locale = 'en';
    expect(kit.text('restored')).toBe(defaultMessagesEn.restored);
    kit.messages = { restored: 'Done.' };
    expect(kit.text('restored')).toBe('Done.');
    kit.locale = 'fr';
    kit.messages = {};
    expect(kit.text('restored')).toBe(defaultMessages.restored);
  });
});

describe('구독 상태 문구', () => {
  const base = new Date(Date.now() + 30 * 86_400_000);
  const sub = (o: Partial<IapSubscription> = {}): IapSubscription => ({ route: 'google', productId: 'pro', planId: '', state: 'paid', active: true, autoRenew: true, expiresAt: base, graceUntil: null, period: '', billingRetry: false, ...o });

  test('기본은 한국어, 앱의 messages로 바꾼다', () => {
    const { kit } = make();
    expect([iapStatusLabel(kit, sub()), iapStatusLabel(kit, sub({ autoRenew: false })), iapStatusLabel(kit, sub({ active: false }))]).toEqual(['이용 중', '해지 예약', '이용하고 있지 않아요']);
    kit.messages = { status_active: 'Active' };
    expect([iapStatusLabel(kit, sub()), iapStatusLabel(kit, sub({ autoRenew: false }))]).toEqual(['Active', '해지 예약']);
  });

  test('결제 실패 유예 중이면 결제 확인 필요', () => {
    const { kit } = make();
    expect(iapStatusLabel(kit, sub({ graceUntil: new Date(base.getTime() + 86_400_000) }))).toBe('결제 확인 필요');
    expect(iapStatusLabel(kit, sub({ graceUntil: new Date(base.getTime() - 1000) }))).toBe('이용 중');
  });

  test('결제 재시도 중이면 권한이 없어도 끝난 구독이 아니라 결제 확인 필요', () => {
    const { kit } = make();
    expect(iapStatusLabel(kit, sub({ active: false, billingRetry: true }))).toBe('결제 확인 필요');
    // 요금제 변경 예약: 다음 상품만 실리고 상태는 이용 중
    const next = parseSubscription({ route: 'apple', productId: 'month', state: 'paid', active: true, autoRenew: true, expiresAt: base.toISOString(), nextProductId: 'year' })!;
    expect([next.productId, next.nextProductId, iapStatusLabel(kit, next)]).toEqual(['month', 'year', '이용 중']);
    expect(parseSubscription({ route: 'apple', productId: 'm', state: 'paid', active: true, autoRenew: true, expiresAt: base.toISOString() })!.nextProductId).toBe('');
  });
});

describe('서버 응답 반영', () => {
  test('권한 이름과 대상별 수량을 그대로, 대상이 없는 앱은 키가 빈 문자열', () => {
    const { entitlements: e } = make();
    e.apply(
      {
        entitlements: ['pro', 3, 'ad_free'],
        unitsByTarget: { '': 5, zero: 0 },
        capPerTarget: 0,
        products: [
          { route: 'google', productId: 'coins10', kind: 'product', units: 10 },
          { route: 'google', productId: 'pro', kind: 'subscription', entitlement: 'pro' },
          '깨짐',
        ],
      },
      false,
    );
    expect([...e.entitlements].sort()).toEqual(['ad_free', 'pro']); // 문자열이 아닌 값은 버린다
    expect([e.has('pro'), e.has('plus'), e.unitsFor(''), e.unitsTotal, e.capPerTarget]).toEqual([true, false, 5, 5, 0]);
    expect('zero' in e.unitsByTarget).toBe(false); // 0은 버린다
    expect(e.products[0]?.units).toBe(10);
    expect(e.products.length).toBe(2);
    // 구매 응답에는 상품 목록이 없다. 있는 칸만 바꾼다
    e.apply({ status: 'granted', unitsByTarget: { '': 15 } }, false);
    expect([e.unitsFor(''), e.products.length, e.has('pro')]).toEqual([15, 2, true]);
  });

  test('사업자 정보는 빈 값을 버리고 앞뒤 공백을 자른다. 계정 연결 값·안 읽은 수·경로도 읽는다', () => {
    const { entitlements: e } = make();
    e.apply({ seller: { name: ' 가게 ', owner: '  ', phone: 7 }, accountToken: 'tok', unreadNotices: 4, routes: ['apple', 'google'] }, false);
    expect(e.seller).toEqual({ name: '가게', phone: '7' });
    expect([e.accountToken, e.unreadNotices, e.routes, e.loaded]).toEqual(['tok', 4, ['apple', 'google'], true]);
  });

  test('구독이 null이면 구독 없음으로 바꾸고, 깨진 구독(만료일 없음)도 없음', () => {
    const { entitlements: e } = make();
    const s = { route: 'google', productId: 'pro', state: 'paid', active: true, autoRenew: true, expiresAt: '2999-01-01T00:00:00Z' };
    e.apply({ subscription: s }, false);
    expect(e.subscription?.productId).toBe('pro');
    e.apply({ subscription: { ...s, expiresAt: '날짜 아님' } }, false);
    expect(e.subscription).toBeNull();
    e.apply({ subscription: s }, false);
    e.apply({ subscription: null }, false);
    expect(e.subscription).toBeNull();
  });
});

describe('기기 사본', () => {
  const sub = { route: 'google', productId: 'pro', state: 'paid', active: true, autoRenew: true };

  test('저장했다가 다시 읽고, 만료가 지난 구독의 권한은 서버 확인 전까지 끈다', async () => {
    const h = harness();
    const e = h.iap.entitlements;
    e.apply({ entitlements: ['pro'], unitsByTarget: { '': 2 }, subscription: { ...sub, expiresAt: '2000-01-01T00:00:00Z' } });
    await Promise.resolve(); // 저장은 기다리지 않고 돈다
    await e.clear().then(() => undefined);
    h.storage.data.set('iap-status:v2', JSON.stringify({ entitlements: ['pro'], unitsByTarget: { '': 2 }, subscription: { ...sub, expiresAt: '2000-01-01T00:00:00Z' } }));
    await e.restore();
    expect(e.unitsFor('')).toBe(2);
    expect(e.has('pro')).toBe(false); // 2000년에 끝난 구독
  });

  test('저장되는 칸: 권한, 수량, 상한, 구독, 사업자 정보. 상품 목록과 계정 연결 값은 남기지 않는다', async () => {
    const h = harness();
    h.iap.entitlements.apply({ entitlements: ['pro'], capPerTarget: 3, accountToken: 'tok', products: [{ route: 'google', productId: 'x', kind: 'product' }], seller: { name: 'n' } });
    await Promise.resolve();
    const saved = JSON.parse(h.storage.data.get('iap-status:v2')!);
    expect(Object.keys(saved).sort()).toEqual(['capPerTarget', 'entitlements', 'seller', 'unitsByTarget']);
  });

  test('깨진 사본은 무시하고, 저장이 실패해도 던지지 않는다', async () => {
    const h = harness();
    h.storage.data.set('iap-status:v2', '{깨짐');
    await h.iap.entitlements.restore();
    expect(h.iap.entitlements.loaded).toBe(false);
    h.storage.data.set('iap-status:v2', '[1]');
    await h.iap.entitlements.restore();
    expect(h.iap.entitlements.loaded).toBe(false);
    h.storage.set = async () => {
      throw new Error('디스크 가득');
    };
    h.iap.entitlements.apply({ entitlements: ['pro'] });
    await Promise.resolve();
    expect(h.iap.entitlements.has('pro')).toBe(true);
  });

  test('clear는 사본을 지우고 비운다', async () => {
    const h = harness();
    h.iap.entitlements.apply({ entitlements: ['pro'] });
    await Promise.resolve();
    await h.iap.entitlements.clear();
    expect(h.storage.data.has('iap-status:v2')).toBe(false);
    expect([h.iap.entitlements.has('pro'), h.iap.entitlements.loaded]).toEqual([false, false]);
  });
});

describe('오프라인', () => {
  const sub = { route: 'google', productId: 'pro', state: 'paid', active: true, autoRenew: true };

  test('서버에 닿지 못하면 만료가 지난 권한을 끄고, 서버 값이 있으면 기기 시계로 끄지 않는다', () => {
    const { entitlements: e } = make();
    // 앱을 켠 뒤 만료일이 지났고 서버에 닿지 못했다
    e.apply({ entitlements: ['pro'], subscription: { ...sub, expiresAt: '2000-01-01T00:00:00Z' } }, false);
    expect(e.has('pro')).toBe(true); // 서버가 준 값은 그대로 쓴다
    e.expireIfStale();
    expect(e.has('pro')).toBe(false);
    // 아직 남은 구독은 그대로
    e.apply({ entitlements: ['pro'], subscription: { ...sub, expiresAt: '2999-01-01T00:00:00Z' } }, false);
    e.expireIfStale();
    expect(e.has('pro')).toBe(true);
  });

  test('유예 중이면 유예 끝까지 믿고, 구독 정보가 없는 사본은 그대로 둔다', () => {
    const now = new Date('2027-01-10T00:00:00Z');
    const s = { ...sub, expiresAt: '2027-01-05T00:00:00Z', graceUntil: '2027-01-12T00:00:00Z' };
    const mk = (g: string | null): IapSubscription => ({ route: 'google', productId: 'pro', planId: '', state: 'paid', active: true, autoRenew: true, expiresAt: new Date(s.expiresAt), graceUntil: g ? new Date(g) : null, period: '', billingRetry: false });
    expect(iapCachedEntitlementsValid(mk(s.graceUntil), now)).toBe(true);
    expect(iapCachedEntitlementsValid(mk(null), now)).toBe(false);
    expect(iapCachedEntitlementsValid(null, now)).toBe(true);
    // 운영자 지급: 유효한 지급이 있으면 끝난 구독이어도 믿고, 기한이 지난 지급만 있으면 믿지 않는다
    const g = (expiresAt: Date | null) => ({ entitlement: 'pro', expiresAt, grantedAt: null });
    expect(iapCachedEntitlementsValid(mk(null), now, [g(null)])).toBe(true);
    expect(iapCachedEntitlementsValid(null, now, [g(new Date(now.getTime() + 1000))])).toBe(true);
    expect(iapCachedEntitlementsValid(null, now, [g(new Date(now.getTime() - 1000))])).toBe(false);
  });

  test('시계를 넣을 수 있다', () => {
    const { entitlements: e } = make(undefined, () => new Date('2999-06-01T00:00:00Z'));
    e.apply({ entitlements: ['pro'], subscription: { ...sub, expiresAt: '2999-01-01T00:00:00Z' } }, false);
    e.expireIfStale();
    expect(e.has('pro')).toBe(false);
  });
});

test('거래를 끝내도 되는 때', () => {
  expect(iapShouldFinish(200)).toBe(true);
  expect(iapShouldFinish(409, 'iap_cap_full')).toBe(true);
  expect(iapShouldFinish(409, 'iap_other_account')).toBe(true);
  expect(iapShouldFinish(422, 'iap_purchase_rejected')).toBe(true);
  expect(iapShouldFinish(422, 'iap_target_missing')).toBe(false); // 대상을 붙여 다시 낸다
  expect(iapShouldFinish(422, 'iap_bad_proof')).toBe(false);
  expect(iapShouldFinish(422, 'iap_unknown_product')).toBe(false);
  expect(iapShouldFinish(404, 'iap_purchase_not_found')).toBe(false);
  expect(iapShouldFinish(429, 'iap_too_many')).toBe(false);
  expect(iapShouldFinish(503)).toBe(false);
  expect(iapShouldFinish(202)).toBe(false);
});

test('문구: 앱이 바꾼 것을 먼저, 없으면 키트 기본 문구, 그것도 없으면 키', () => {
  const { kit } = make();
  expect(kit.text('restored')).toBe(defaultMessages.restored);
  kit.messages = { restored: 'Restored.' };
  expect(kit.text('restored')).toBe('Restored.');
  expect(kit.text('pending')).toBe(defaultMessages.pending);
  expect(kit.text('없는 키')).toBe('없는 키');
});

test('결제가 꺼져 있으면 아무 일도 하지 않고 스토어도 만들지 않는다', async () => {
  const iap = createIap({ enabled: false, api: async () => { throw new Error('서버를 부르면 안 된다'); }, storage: memoryStorage(), store: noStore });
  await iap.service.start();
  await iap.service.refresh();
  iap.service.onForeground();
  expect(iap.service.synced).toBe(false);
});
