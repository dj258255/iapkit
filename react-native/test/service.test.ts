// Flutter판 '구매 결과 처리' 묶음과 같은 항목, 그리고 서비스의 규칙들(거래 끝내기, 다시 내기, 결제 의도, 복원, 잠금 풀기).
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';
import { defaultMessages, IapApiError, IapSignedOut, StoreUnfinishedExistsError, type IapProduct, type StoreProduct } from '../src';
import { bodiesOf, bought, harness, type Harness } from './helpers';

const text = (k: string) => defaultMessages[k]!;
const ok = (status = 'granted') => ({ status, entitlements: ['pro'] });
const flush = async () => {
  for (let i = 0; i < 20; i++) await Promise.resolve();
};

const proSub: IapProduct = { route: 'google', productId: 'pro', kind: 'subscription', units: 0 };
const coins: IapProduct = { route: 'google', productId: 'coins', kind: 'product', units: 10 };
const storeProduct = (productId: string, kind: StoreProduct['kind'] = 'subscription'): StoreProduct => ({
  productId, kind, price: '$1', google: kind === 'subscription' ? { offers: [{ basePlanId: 'monthly', offerId: null, offerToken: 'tok-m', phases: [{ billingPeriod: 'P1M', formattedPrice: '$1' }] }, { basePlanId: 'yearly', offerId: null, offerToken: 'tok-y', phases: [{ billingPeriod: 'P1Y', formattedPrice: '$10' }] }] } : undefined,
});

describe('구매 결과 처리', () => {
  let h: Harness;
  let svc: Harness['iap']['service'];
  beforeEach(() => {
    h = harness();
    svc = h.iap.service;
  });

  test('구매: 서버가 받아 주면 권한이 켜지고, 낸 것은 증거 · 상품 · 복원 아님', async () => {
    h.routes['POST /iap/purchases'] = () => ok();
    svc.busy = true;
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['granted', null, false]);
    expect(h.iap.entitlements.has('pro')).toBe(true);
    const body = bodiesOf(h, 'POST /iap/purchases')[0]!;
    expect([body.productId, body.proof, body.restore, body.route]).toEqual(['pro', 'proof-1', false, 'google']);
    expect('target' in body || 'reservation' in body).toBe(false); // 대상이 없는 앱
  });

  test('복원: 복원으로 내고, 되살아났다고 알린다. 이미 반영된 것도 같다', async () => {
    for (const status of ['granted', 'already']) {
      h.iap.service.reset();
      h.calls.length = 0;
      h.routes['POST /iap/purchases'] = () => ok(status);
      await svc.handleEvent(bought('restored'));
      expect(bodiesOf(h, 'POST /iap/purchases')[0]!.restore).toBe(true);
      expect(svc.lastResult).toBe(status === 'already' ? 'already' : 'granted');
      expect(svc.lastMessage).toBe(text('restored'));
      expect(h.iap.entitlements.has('pro')).toBe(true);
    }
  });

  test('지금 산 결제가 already로 와도(스토어 알림이 먼저 서버에 닿음) 새 결제로 알린다. 옛 거래와 사지 않은 상품은 already 그대로', async () => {
    h.routes['POST /iap/purchases'] = () => ok('already');
    const now = Date.now();
    const buying = (id: string | null) => ((svc as unknown as { buying: string | null }).buying = id);
    // 방금 결제한 거래: granted, 복원 문구 없음
    buying('pro');
    await svc.handleEvent(bought('purchased', { purchasedAt: now - 5000 }));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['granted', null]);
    // 거래 시각을 모르면 지금 산 상품이라는 것만 믿는다
    svc.reset();
    buying('pro');
    await svc.handleEvent(bought('purchased'));
    expect(svc.lastResult).toBe('granted');
    // 이미 구독 중인 상품을 다시 사려 해 스토어가 옛 거래를 돌려준 경우
    svc.reset();
    buying('pro');
    await svc.handleEvent(bought('purchased', { purchasedAt: now - 60 * 60 * 1000 }));
    expect(svc.lastResult).toBe('already');
    // 사는 중이 아닌데 온 거래(앱을 켤 때 다시 낸 것)
    svc.reset();
    await svc.handleEvent(bought('purchased', { purchasedAt: now - 5000 }));
    expect(svc.lastResult).toBe('already');
  });

  test('끝난 구독의 구매: 권한을 켜지 않고 끝났다고 알린다', async () => {
    h.routes['POST /iap/purchases'] = () => ({ status: 'inactive', entitlements: [] });
    await svc.handleEvent(bought('restored'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['inactive', text('expired')]);
    expect(h.iap.entitlements.has('pro')).toBe(false);
  });

  test('서버가 아직 확인 중(202)이면 실패가 아니라 기다리는 중이다', async () => {
    h.routes['POST /iap/purchases'] = () => null;
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['pending', text('checking')]);
    expect(h.iap.entitlements.has('pro')).toBe(false);
  });

  test('서버에 닿지 못하거나 잠깐 안 되면 다시 시도, 서버가 거절하면 거절(서버가 준 말 그대로)', async () => {
    h.routes['POST /iap/purchases'] = () => { throw new IapApiError(503, 'unavailable', '잠시 뒤 다시'); };
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['retryLater', '잠시 뒤 다시']);
    svc.reset();
    h.routes['POST /iap/purchases'] = () => { throw new IapApiError(409, 'iap_cap_full', '이미 모두 열었어요'); };
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['rejected', '이미 모두 열었어요']);
    svc.reset();
    h.routes['POST /iap/purchases'] = () => { throw new Error('network'); };
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['retryLater', text('submit_failed')]);
    svc.reset();
    h.routes['POST /iap/purchases'] = () => { throw new IapSignedOut(); };
    await svc.handleEvent(bought('purchased'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['retryLater', text('submit_failed')]);
    expect(h.iap.entitlements.has('pro')).toBe(false);
  });

  test('증거가 비었으면 서버에 내지 않는다', async () => {
    h.routes['POST /iap/purchases'] = () => ok();
    await svc.handleEvent(bought('purchased', { proof: '' }));
    expect(h.calls).toEqual([]);
    expect([svc.lastResult, svc.lastMessage]).toEqual(['retryLater', text('submit_failed')]);
  });

  test('결제 대기와 취소: 서버에 내지 않고, 대기는 안내를 · 취소는 말없이 버튼만 푼다', async () => {
    svc.busy = true;
    await svc.handleEvent(bought('canceled'));
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['rejected', null, false]);
    svc.busy = true;
    await svc.handleEvent(bought('pending'));
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['pending', text('pending'), false]);
    expect(h.calls).toEqual([]);
  });

  test('대기 중에 같은 상품을 다시 사려다 스토어 창을 닫으면 대기 안내가 남는다. 대기 결제가 끝나면 지운다', async () => {
    h.routes['POST /iap/purchases'] = () => ok();
    svc.busy = true;
    await svc.handleEvent(bought('pending'));
    // 다시 사기: 구글이 "Purchase already pending"을 보이고, 닫으면 취소가 온다
    svc.busy = true;
    await svc.handleEvent(bought('canceled'));
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['pending', text('pending'), false]);
    // 대기하던 결제가 끝났다: 그 뒤의 취소는 보통 취소다
    await svc.handleEvent(bought('purchased'));
    expect(svc.lastResult).toBe('granted');
    svc.busy = true;
    await svc.handleEvent(bought('canceled'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['rejected', null]);
    // 진행 중인 결제 없이 온 취소는 대기 결제 자체가 끝난 것이다(보호자 거절 등)
    svc.busy = true;
    await svc.handleEvent(bought('pending'));
    await svc.handleEvent(bought('canceled'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['rejected', null]);
    svc.busy = true;
    await svc.handleEvent(bought('canceled'));
    expect([svc.lastResult, svc.lastMessage]).toEqual(['rejected', null]);
  });

  test('구매를 확인하는 사이 로그아웃하면 앞 계정의 결과를 새 계정에 넣지 않는다(거래는 끝낸다)', async () => {
    h = harness('apple');
    svc = h.iap.service;
    h.routes['POST /iap/purchases'] = () => {
      svc.reset(); // 서버가 답하기 전에 계정이 바뀌었다
      return ok();
    };
    await svc.handleEvent(bought('purchased', { needsFinish: true }));
    expect(h.iap.entitlements.has('pro')).toBe(false);
    expect([svc.lastResult, svc.lastMessage]).toEqual([null, null]);
    expect(h.store.finished.length).toBe(1);
  });

  test('상한을 넘게 산 구매(overCap): 지급 처리하되 안내 문구를 보이고 거래는 끝낸다', async () => {
    h = harness('apple');
    svc = h.iap.service;
    h.routes['POST /iap/purchases'] = () => ({ status: 'granted', overCap: true });
    await svc.handleEvent(bought('purchased', { needsFinish: true }));
    expect([svc.lastResult, svc.lastMessage, h.store.finished.length]).toEqual(['granted', text('over_cap'), 1]);
  });
});

describe('서버 응답에 따라 스토어 거래를 끝내는가(애플)', () => {
  const cases: [string, () => unknown, boolean][] = [
    ['200 지급', () => ok(), true],
    ['409 환불된 거래', () => { throw new IapApiError(409, 'iap_purchase_refunded', 'x'); }, true],
    ['409 다른 계정', () => { throw new IapApiError(409, 'iap_other_account', 'x'); }, true],
    ['422 받지 않는 거래', () => { throw new IapApiError(422, 'iap_purchase_rejected', 'x'); }, true],
    ['422 증거 확인 못 함', () => { throw new IapApiError(422, 'iap_bad_proof', 'x'); }, false],
    ['422 대상을 모름', () => { throw new IapApiError(422, 'iap_target_missing', 'x'); }, false],
    ['422 모르는 상품', () => { throw new IapApiError(422, 'iap_unknown_product', 'x'); }, false],
    ['404 스토어에 없음', () => { throw new IapApiError(404, 'iap_purchase_not_found', 'x'); }, false],
    ['429 요청이 많음', () => { throw new IapApiError(429, 'iap_too_many', 'x'); }, false],
    ['503 스토어 확인 실패', () => { throw new IapApiError(503, 'iap_store_unavailable', 'x'); }, false],
    ['202 결제 대기', () => null, false],
    ['통신 실패', () => { throw new Error('net'); }, false],
  ];
  test.each(cases)('%s', async (_name, reply, finished) => {
    const h = harness('apple');
    h.routes['POST /iap/purchases'] = reply;
    await h.iap.service.handleEvent(bought('purchased', { needsFinish: true }));
    expect(h.store.finished.length).toBe(finished ? 1 : 0);
  });

  test('이미 끝난 거래(needsFinish가 아님)는 다시 끝내지 않고, 구글은 서버 응답이 200이어도 앱이 끝내지 않는다', async () => {
    const a = harness('apple');
    a.routes['POST /iap/purchases'] = () => ok();
    await a.iap.service.handleEvent(bought('purchased', { needsFinish: false }));
    expect(a.store.finished).toEqual([]);
    const g = harness('google');
    g.routes['POST /iap/purchases'] = () => ok();
    await g.iap.service.handleEvent(bought('purchased', { needsFinish: true }));
    expect(g.store.finished).toEqual([]);
  });

  test('애플: 취소·오류 이벤트의 거래는 앱이 끝낸다. 끝내기가 실패해도 이어 간다', async () => {
    const h = harness('apple');
    h.store.finish = async () => { throw new Error('finish 실패'); };
    h.iap.service.busy = true;
    await h.iap.service.handleEvent(bought('canceled', { needsFinish: true }));
    expect(h.iap.service.lastResult).toBe('rejected');
    h.iap.service.busy = true;
    await h.iap.service.handleEvent(bought('error', { needsFinish: true }));
    expect([h.iap.service.lastResult, h.iap.service.lastMessage]).toEqual(['retryLater', text('not_paid')]);
  });
});

describe('앱을 켤 때 끝나지 않은 거래 다시 내기', () => {
  test('구글: 서버에 내고 결과를 반영한다. 앱이 확인하지는 않는다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => ({ entitlements: [], products: [] });
    h.routes['POST /iap/purchases'] = () => ok();
    h.store.unfinished = [{ productId: 'pro', proof: 'tok-old' }];
    await h.iap.service.start();
    await flush();
    expect(bodiesOf(h, 'POST /iap/purchases').map((b) => [b.proof, b.restore])).toEqual([['tok-old', false]]);
    expect(h.iap.entitlements.has('pro')).toBe(true);
    expect(h.store.finished).toEqual([]);
  });

  test('애플: 끝내도 되는 것만 끝낸다. 증거가 빈 것은 건너뛴다', async () => {
    const h = harness('apple');
    h.routes['GET /iap/me'] = () => ({ entitlements: [], products: [] });
    h.routes['POST /iap/purchases'] = (b) => {
      if ((b as { proof: string }).proof === 'jws-503') throw new IapApiError(503, 'iap_store_unavailable', 'x');
      return ok();
    };
    h.store.unfinished = [
      { productId: 'a', proof: 'jws-ok', needsFinish: true },
      { productId: 'b', proof: 'jws-503', needsFinish: true },
      { productId: 'c', proof: '', needsFinish: true },
    ];
    await h.iap.service.start();
    await flush();
    expect(h.store.finished.map((t) => t.productId)).toEqual(['a']);
    expect(bodiesOf(h, 'POST /iap/purchases').length).toBe(2);
  });

  test('이벤트와 다시 내기가 같은 거래를 겹쳐 내지 않는다', async () => {
    const h = harness('apple');
    let n = 0;
    h.routes['GET /iap/me'] = () => ({ entitlements: [], products: [] });
    h.routes['POST /iap/purchases'] = async () => { n++; await flush(); return ok(); };
    h.store.unfinished = [{ productId: 'pro', proof: 'same', needsFinish: true }];
    const ev = h.iap.service.handleEvent(bought('purchased', { proof: 'same', needsFinish: true }));
    await h.iap.service.start();
    await ev;
    await flush();
    expect(n).toBe(1);
  });

  test('구글: 앞으로 올 때 다시 묻되 1분 안에는 두 번 묻지 않는다', async () => {
    vi.useFakeTimers();
    try {
      const h = harness();
      h.routes['GET /iap/me'] = () => ({ entitlements: [], products: [] });
      h.routes['POST /iap/purchases'] = () => ok();
      let asked = 0;
      h.store.getUnfinished = async () => (asked++, [{ productId: 'pro', proof: 'tok' }]);
      await h.iap.service.start();
      await flush();
      expect(asked).toBe(1);
      h.iap.service.onForeground();
      await flush();
      expect(asked).toBe(1);
      await vi.advanceTimersByTimeAsync(61_000);
      h.iap.service.onForeground();
      await flush();
      expect(asked).toBe(2);
    } finally {
      vi.useRealTimers();
    }
  });

  test('스토어에 닿지 못해도 던지지 않는다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => ({});
    h.store.getUnfinished = async () => { throw new Error('스토어 없음'); };
    await expect(h.iap.service.start()).resolves.toBeUndefined();
    await flush();
  });
});

describe('서버 상태와 상품 받기(refresh)', () => {
  const me = { entitlements: ['pro'], accountToken: 'acct', products: [{ route: 'google', productId: 'pro', kind: 'subscription' }, { route: 'apple', productId: 'ios-only', kind: 'subscription' }, { route: 'google', productId: 'coins', kind: 'product', units: 10 }] };

  test('이 기기의 경로 상품만 스토어에 묻고, 요금제는 월간 먼저', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => me;
    h.store.products = [storeProduct('pro'), storeProduct('coins', 'product')];
    const asked: string[][] = [];
    const q = h.store.queryProducts;
    h.store.queryProducts = async (items) => (asked.push(items.map((i) => i.productId)), q(items));
    await h.iap.service.refresh();
    expect(asked).toEqual([['pro', 'coins']]);
    expect(h.iap.service.synced).toBe(true);
    expect(h.iap.service.plans.map((p) => [p.period, p.planId])).toEqual([['month', 'monthly'], ['year', 'yearly']]);
    expect(Object.keys(h.iap.service.details).sort()).toEqual(['coins', 'pro']);
    expect(h.iap.service.loading).toBe(false);
  });

  test('서버에 닿지 못하면 지난번 값으로 두고 만료가 지난 권한은 끈다. 스토어는 묻지 않는다', async () => {
    const h = harness();
    h.iap.entitlements.apply({ entitlements: ['pro'], subscription: { route: 'google', productId: 'pro', state: 'paid', active: true, autoRenew: true, expiresAt: '2000-01-01T00:00:00Z' } }, false);
    h.routes['GET /iap/me'] = () => { throw new Error('offline'); };
    h.store.queryProducts = async () => { throw new Error('묻지 않아야 한다'); };
    await h.iap.service.refresh();
    expect([h.iap.entitlements.has('pro'), h.iap.service.synced, h.iap.service.loading]).toEqual([false, false, false]);
  });

  test('스토어를 못 쓰거나 묻다가 실패하면 상품 없이 둔다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => me;
    h.store.available = false;
    await h.iap.service.refresh();
    expect([h.iap.service.synced, h.iap.service.plans]).toEqual([true, []]);
    h.store.available = true;
    h.store.queryProducts = async () => { throw new Error('스토어 오류'); };
    await h.iap.service.refresh();
    expect([h.iap.service.plans, h.iap.service.loading]).toEqual([[], false]);
  });

  test('받는 사이 로그아웃하면 앞 계정의 응답을 버린다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => { h.iap.service.reset(); return me; };
    await h.iap.service.refresh();
    expect([h.iap.entitlements.has('pro'), h.iap.service.synced]).toEqual([false, false]);
    // 새 계정의 refresh가 돌 수 있다
    h.routes['GET /iap/me'] = () => me;
    await h.iap.service.refresh();
    expect(h.iap.entitlements.has('pro')).toBe(true);
  });

  test('이미 받는 중이면 겹쳐 받지 않는다', async () => {
    const h = harness();
    let n = 0;
    h.routes['GET /iap/me'] = async () => (n++, await flush(), me);
    await Promise.all([h.iap.service.refresh(), h.iap.service.refresh()]);
    expect(n).toBe(1);
  });
});

describe('구독 사기', () => {
  let h: Harness;
  let svc: Harness['iap']['service'];
  beforeEach(async () => {
    h = harness();
    svc = h.iap.service;
    h.routes['GET /iap/me'] = () => ({ accountToken: 'acct-uuid', products: [{ route: 'google', productId: 'pro', kind: 'subscription' }] });
    h.store.products = [storeProduct('pro')];
    await svc.refresh();
  });

  test('고른 요금제의 제안 토큰과 계정 연결 값을 스토어에 넘긴다. 서버에는 결제 의도를 남기지 않는다', async () => {
    const plan = svc.plans.find((p) => p.period === 'year')!;
    await svc.buy(proSub, { plan });
    expect(h.store.purchases).toHaveLength(1);
    expect(h.store.purchases[0]).toMatchObject({ accountToken: 'acct-uuid', offerToken: 'tok-y', basePlanId: 'yearly', consumable: false });
    expect(svc.busy).toBe(true);
    expect(h.calls.filter((c) => c.path === '/iap/intent')).toEqual([]);
  });

  test('이미 결제 중이면 무시한다(연타)', async () => {
    await svc.buy(proSub, { plan: svc.plans[0] });
    await svc.buy(proSub, { plan: svc.plans[0] });
    expect(h.store.purchases).toHaveLength(1);
  });

  test('계정 연결 값을 아직 못 받았으면 알리고 다시 받아 둔다', async () => {
    h.iap.entitlements.accountToken = '';
    h.calls.length = 0;
    await svc.buy(proSub, { plan: svc.plans[0] });
    expect([svc.lastResult, svc.lastMessage, svc.busy, h.store.purchases.length]).toEqual(['retryLater', text('start_failed'), false, 0]);
    await flush();
    expect(h.calls.some((c) => c.path === '/iap/me')).toBe(true);
  });

  test('스토어 상품 정보가 없으면 같다', async () => {
    await svc.buy({ ...proSub, productId: 'ghost' });
    expect([svc.lastResult, h.store.purchases.length]).toEqual(['retryLater', 0]);
  });

  test('결제창을 못 띄우면(false) 또는 던지면 시작 실패로 끝낸다', async () => {
    h.store.purchaseResult = false;
    await svc.buy(proSub, { plan: svc.plans[0] });
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['retryLater', text('start_failed'), false]);
    h.store.purchaseResult = new Error('billing');
    await svc.buy(proSub, { plan: svc.plans[0] });
    expect([svc.lastResult, svc.busy]).toEqual(['retryLater', false]);
  });
});

describe('한 번 사는 상품과 결제 의도', () => {
  let h: Harness;
  let svc: Harness['iap']['service'];
  const intentOk = (reservation: string | undefined = 'r1') => () => ({ token: 'tok-for-target', ...(reservation ? { reservation } : {}) });
  beforeEach(async () => {
    h = harness('google', () => '2026');
    svc = h.iap.service;
    h.routes['GET /iap/me'] = () => ({ accountToken: 'acct', products: [{ route: 'google', productId: 'coins', kind: 'product', units: 10 }] });
    h.store.products = [storeProduct('coins', 'product')];
    await svc.refresh();
  });

  test('결제 전에 대상·수량으로 의도를 남기고, 서버가 준 토큰을 스토어에 넘기고, 고른 것을 기기에 남긴다', async () => {
    h.routes['POST /iap/intent'] = intentOk();
    await svc.buy(coins, { target: '2027' });
    expect(bodiesOf(h, 'POST /iap/intent')).toEqual([{ target: '2027', units: 10 }]);
    expect(h.store.purchases[0]).toMatchObject({ accountToken: 'tok-for-target', consumable: true });
    await flush();
    expect(JSON.parse(h.storage.data.get('iap-buying:v1')!)).toEqual({ product: 'coins', target: '2027', reservation: 'r1' });
  });

  test('대상을 안 주면 기본 대상, 기본 대상이 빈 값이면 target 칸을 보내지 않는다', async () => {
    h.routes['POST /iap/intent'] = intentOk();
    await svc.buy(coins);
    expect(bodiesOf(h, 'POST /iap/intent')[0]).toEqual({ target: '2026', units: 10 });
    const g = harness();
    g.routes['GET /iap/me'] = () => ({ products: [{ route: 'google', productId: 'coins', kind: 'product', units: 10 }] });
    g.routes['POST /iap/intent'] = intentOk();
    g.store.products = [storeProduct('coins', 'product')];
    await g.iap.service.refresh();
    await g.iap.service.buy(coins);
    expect(bodiesOf(g, 'POST /iap/intent')[0]).toEqual({ units: 10 });
  });

  test('구매 제출에는 고른 대상과 의도 번호가 실리고, 처리되면 기기에 남긴 것을 지운다', async () => {
    h.routes['POST /iap/intent'] = intentOk();
    h.routes['POST /iap/purchases'] = () => ({ status: 'granted', unitsByTarget: { '2027': 10 } });
    await svc.buy(coins, { target: '2027' });
    await flush();
    await svc.handleEvent(bought('purchased', { productId: 'coins' }));
    await flush();
    const body = bodiesOf(h, 'POST /iap/purchases')[0]!;
    expect([body.target, body.reservation]).toEqual(['2027', 'r1']);
    expect(h.storage.data.has('iap-buying:v1')).toBe(false);
    expect(h.iap.entitlements.unitsFor('2027')).toBe(10);
  });

  test('앱이 꺼졌다 켜진 뒤: 기기에 남긴 그 상품의 결제를 옛 거래에 붙인다. 다른 상품에는 붙이지 않는다', async () => {
    h.storage.data.set('iap-buying:v1', JSON.stringify({ product: 'coins', target: '2027', reservation: 'r9' }));
    h.routes['POST /iap/purchases'] = () => ({ status: 'granted' });
    await svc.handleEvent(bought('purchased', { productId: 'other' }));
    let body = bodiesOf(h, 'POST /iap/purchases')[0]!;
    expect([body.target, body.reservation]).toEqual(['2026', undefined]); // 기본 대상
    expect(h.storage.data.has('iap-buying:v1')).toBe(true);
    await svc.handleEvent(bought('purchased', { productId: 'coins', proof: 'p2' }));
    body = bodiesOf(h, 'POST /iap/purchases')[1]!;
    expect([body.target, body.reservation]).toEqual(['2027', 'r9']);
    await flush();
    expect(h.storage.data.has('iap-buying:v1')).toBe(false);
  });

  test('상한에 닿았으면(iap_cap_full) 결제창 없이 수량을 다시 받고 서버 문구를 보인다', async () => {
    h.routes['POST /iap/intent'] = () => { throw new IapApiError(409, 'iap_cap_full', '이미 모두 열었어요'); };
    h.calls.length = 0;
    await svc.buy(coins);
    expect(h.store.purchases).toEqual([]);
    expect([svc.lastResult, svc.lastMessage, svc.busy]).toEqual(['rejected', '이미 모두 열었어요', false]);
    expect(h.calls.some((c) => c.path === '/iap/me')).toBe(true);
  });

  test('이 대상의 결제가 이미 진행 중이면(iap_target_busy) 결제창 없이 대기로 알린다(서버 문구 그대로)', async () => {
    h.routes['POST /iap/intent'] = () => { throw new IapApiError(409, 'iap_target_busy', '잠시 뒤에요'); };
    await svc.buy(coins);
    expect([svc.lastResult, svc.lastMessage, svc.busy, h.store.purchases.length]).toEqual(['pending', '잠시 뒤에요', false, 0]);
  });

  test('의도를 못 남기면(서버 오류, 토큰 없음) 시작 실패. 결제창을 띄우지 않는다', async () => {
    h.routes['POST /iap/intent'] = () => { throw new IapApiError(500, 'internal_error', 'x'); };
    await svc.buy(coins);
    expect([svc.lastResult, svc.lastMessage, h.store.purchases.length]).toEqual(['retryLater', text('start_failed'), 0]);
    svc.reset();
    h.routes['POST /iap/intent'] = () => ({ reservation: 'r' }); // 토큰 없음
    await svc.buy(coins);
    expect(h.store.purchases.length).toBe(0);
  });

  test('결제창을 못 띄우면 의도를 지우고 기기에 남긴 것도 지운다', async () => {
    h.routes['POST /iap/intent'] = intentOk('r5');
    h.routes['POST /iap/intent/release'] = () => null;
    h.store.purchaseResult = false;
    await svc.buy(coins);
    await flush();
    expect(bodiesOf(h, 'POST /iap/intent/release')).toEqual([{ reservation: 'r5' }]);
    expect(h.storage.data.has('iap-buying:v1')).toBe(false);
  });

  test('취소하면 의도를 지운다. 결제 대기는 지우지 않는다', async () => {
    h.routes['POST /iap/intent'] = intentOk('r6');
    h.routes['POST /iap/intent/release'] = () => null;
    await svc.buy(coins);
    await svc.handleEvent(bought('pending', { productId: 'coins' }));
    await flush();
    expect(bodiesOf(h, 'POST /iap/intent/release')).toEqual([]);
    expect(h.storage.data.has('iap-buying:v1')).toBe(true);
    await svc.buy(coins);
    await svc.handleEvent(bought('canceled', { productId: 'coins' }));
    await flush();
    expect(bodiesOf(h, 'POST /iap/intent/release')).toEqual([{ reservation: 'r6' }]);
    expect(h.storage.data.has('iap-buying:v1')).toBe(false);
  });

  test('다른 상품의 옛 취소는 지금 결제의 의도를 지우지 않는다', async () => {
    h.routes['POST /iap/intent'] = intentOk('r7');
    h.routes['POST /iap/intent/release'] = () => null;
    await svc.buy(coins);
    await svc.handleEvent(bought('canceled', { productId: 'old' }));
    await flush();
    expect(bodiesOf(h, 'POST /iap/intent/release')).toEqual([]);
    expect(svc.busy).toBe(true); // 지금 결제의 버튼을 풀지 않는다
  });

  test('안드로이드의 취소 이벤트는 상품 ID가 비어 온다: 지금 결제의 것으로 본다', async () => {
    h.routes['POST /iap/intent'] = intentOk('r8');
    h.routes['POST /iap/intent/release'] = () => null;
    await svc.buy(coins);
    await svc.handleEvent(bought('canceled', { productId: '' }));
    await flush();
    expect(bodiesOf(h, 'POST /iap/intent/release')).toEqual([{ reservation: 'r8' }]);
    expect(svc.busy).toBe(false);
  });

  test('로그아웃하면 기기에 남긴 결제를 지운다. 의도를 기다리던 중이면 앞 계정의 결제를 잇지 않는다', async () => {
    h.routes['POST /iap/intent'] = () => { svc.reset(); return { token: 't', reservation: 'r' }; };
    await svc.buy(coins);
    expect(h.store.purchases).toEqual([]);
    expect(h.storage.data.has('iap-buying:v1')).toBe(false);
  });
});

describe('구독끼리는 같은 결제로 본다', () => {
  test('연간을 사는데 스토어가 이미 쓰는 월간 구독 거래를 돌려주면 그 결과로 버튼을 푼다. 한 번 사는 상품의 거래는 그대로 기다린다', async () => {
    const h = harness('apple');
    h.iap.entitlements.apply({ products: [
      { route: 'apple', productId: 'pro.month', kind: 'subscription' },
      { route: 'apple', productId: 'pro.year', kind: 'subscription' },
      { route: 'apple', productId: 'coins', kind: 'product', units: 1 },
    ] }, false);
    const msg = '다른 계정에 연결된 구매예요. 구독은 구매 복원으로 이 계정에 옮길 수 있어요';
    h.routes['POST /iap/purchases'] = () => { throw new IapApiError(409, 'iap_other_account', msg); };
    const svc = h.iap.service;
    const active = (id: string) => ((svc as unknown as { active: string | null }).active = id);
    svc.busy = true;
    active('pro.year');
    await svc.handleEvent(bought('purchased', { productId: 'pro.month' }));
    expect([svc.busy, svc.lastMessage]).toEqual([false, msg]);
    svc.reset();
    expect((svc as unknown as { active: string | null }).active).toBeNull();
    h.routes['POST /iap/purchases'] = () => ok();
    svc.busy = true;
    active('pro.year');
    await svc.handleEvent(bought('purchased', { productId: 'coins' }));
    expect(svc.busy).toBe(true);
  });
});

describe('안드로이드: 결제 오류 때 지난 구매 다시 내기', () => {
  test('서버가 받아 끝낸 것이 있으면 확인했다고, 남은 것이 있으면 아직 못 산다고 알린다', async () => {
    for (const [reply, key] of [[() => ok(), 'unfinished_cleared'], [() => { throw new IapApiError(503, 'x', 'x'); }, 'unfinished_left']] as const) {
      const h = harness();
      h.routes['POST /iap/purchases'] = reply;
      h.store.unfinished = [{ productId: 'coins', proof: 'old' }];
      h.iap.service.busy = true;
      await h.iap.service.handleEvent(bought('error', { productId: '' }));
      expect([h.iap.service.lastResult, h.iap.service.lastMessage]).toEqual(['retryLater', text(key)]);
    }
  });

  test('다시 낼 것이 없으면 결제가 이뤄지지 않았다고만 알린다. 1분 제한이 있어도 이때는 바로 묻는다', async () => {
    const h = harness();
    h.store.unfinished = [];
    h.iap.service.busy = true;
    await h.iap.service.handleEvent(bought('error', { productId: '' }));
    expect(h.iap.service.lastMessage).toBe(text('not_paid'));
    h.iap.service.busy = true;
    await h.iap.service.handleEvent(bought('error', { productId: '' }));
    expect(h.iap.service.lastMessage).toBe(text('not_paid'));
  });

  test('"이미 가진 상품"으로 거절됐는데 다시 낼 것이 없으면(다른 계정에 연결된 구독) 까닭과 구매 복원 길을 알린다', async () => {
    const h = harness();
    h.store.unfinished = [];
    h.iap.service.busy = true;
    await h.iap.service.handleEvent({ ...bought('error', { productId: '' }), alreadyOwned: true });
    expect([h.iap.service.busy, h.iap.service.lastMessage]).toEqual([false, text('owned_elsewhere')]);
  });

  test('다시 내는 사이 로그아웃하면 새 계정의 문구를 건드리지 않는다', async () => {
    const h = harness();
    h.store.getUnfinished = async () => { h.iap.service.reset(); return [{ productId: 'coins', proof: 'old' }]; };
    h.iap.service.busy = true;
    await h.iap.service.handleEvent(bought('error', { productId: '' }));
    expect([h.iap.service.lastResult, h.iap.service.lastMessage]).toEqual([null, null]);
    expect(h.calls.filter((c) => c.path === '/iap/purchases')).toEqual([]);
  });
});

describe('애플: 같은 상품에 끝내지 않은 거래가 있어 새 결제가 막힐 때', () => {
  async function setup(reply: () => unknown) {
    const h = harness('apple');
    h.routes['GET /iap/me'] = () => ({ accountToken: 'acct', products: [{ route: 'apple', productId: 'pro', kind: 'subscription' }] });
    h.routes['POST /iap/purchases'] = reply;
    h.store.products = [{ productId: 'pro', kind: 'subscription', price: '$1', apple: { subscriptionPeriod: { unit: 'month', value: 1 } } }];
    h.store.unfinished = [{ productId: 'pro', proof: 'jws-old', needsFinish: true }];
    h.store.purchaseResult = new StoreUnfinishedExistsError();
    await h.iap.service.refresh();
    await h.iap.service.buy({ route: 'apple', productId: 'pro', kind: 'subscription', units: 0 }, { plan: h.iap.service.plans[0] });
    return h;
  }

  test('꺼내 서버에 내고, 끝내도 되면 끝낸 뒤 확인했다고 알린다', async () => {
    const h = await setup(() => ok());
    expect(h.store.finished.map((t) => t.proof)).toEqual(['jws-old']);
    expect([h.iap.service.lastResult, h.iap.service.lastMessage, h.iap.service.busy]).toEqual(['retryLater', text('unfinished_cleared'), false]);
  });

  test('서버가 끝내라고 하지 않으면 남기고 아직 못 산다고 알린다', async () => {
    const h = await setup(() => { throw new IapApiError(503, 'iap_store_unavailable', 'x'); });
    expect(h.store.finished).toEqual([]);
    expect(h.iap.service.lastMessage).toBe(text('unfinished_left'));
  });
});

describe('복원', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  test('복원할 것이 없으면 잠깐 기다렸다가 "복원할 것이 없어요"', async () => {
    const h = harness();
    const p = h.iap.service.restorePurchases();
    await vi.advanceTimersByTimeAsync(2900);
    expect(h.iap.service.busy).toBe(true);
    await vi.advanceTimersByTimeAsync(200);
    await p;
    expect([h.iap.service.lastResult, h.iap.service.lastMessage, h.iap.service.busy, h.store.restored]).toEqual(['inactive', text('nothing_to_restore'), false, 1]);
  });

  test('스토어가 복원한 구매를 서버에 복원으로 내고, 결과는 되살렸다는 알림', async () => {
    const h = harness();
    h.routes['POST /iap/purchases'] = () => ok();
    h.store.restore = async () => { void h.iap.service.handleEvent(bought('restored')); };
    const p = h.iap.service.restorePurchases();
    await vi.advanceTimersByTimeAsync(3100);
    await p;
    expect(bodiesOf(h, 'POST /iap/purchases')[0]!.restore).toBe(true);
    expect([h.iap.service.lastResult, h.iap.service.lastMessage]).toEqual(['granted', text('restored')]);
  });

  test('복원 중에 purchased로 온 구매도 복원으로 낸다(react-native-iap은 복원을 purchased로 준다)', async () => {
    const h = harness();
    h.routes['POST /iap/purchases'] = () => ok();
    h.store.restore = async () => { void h.iap.service.handleEvent(bought('purchased')); };
    const p = h.iap.service.restorePurchases();
    await vi.advanceTimersByTimeAsync(3100);
    await p;
    expect(bodiesOf(h, 'POST /iap/purchases')[0]!.restore).toBe(true);
  });

  test('서버에 내는 중이면 끝날 때까지 기다린다(먼저 "복원할 것이 없어요"를 보이지 않는다)', async () => {
    const h = harness();
    let release!: () => void;
    h.routes['POST /iap/purchases'] = () => new Promise((r) => { release = () => r(ok()); });
    h.store.restore = async () => { void h.iap.service.handleEvent(bought('restored')); };
    const p = h.iap.service.restorePurchases();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(h.iap.service.busy).toBe(true);
    release();
    await vi.advanceTimersByTimeAsync(600);
    await p;
    expect(h.iap.service.lastResult).toBe('granted');
  });

  test('스토어 오류면 복원하지 못했다고. 이미 진행 중이면 무시', async () => {
    const h = harness();
    h.store.restoreError = new Error('store');
    await h.iap.service.restorePurchases();
    expect([h.iap.service.lastResult, h.iap.service.lastMessage]).toEqual(['retryLater', text('restore_failed')]);
    h.iap.service.busy = true;
    h.store.restored = 0;
    await h.iap.service.restorePurchases();
    expect(h.store.restored).toBe(0);
  });

  test('복원을 기다리는 사이 로그아웃하면 새 계정의 작업을 끝내지 않는다', async () => {
    const h = harness();
    const p = h.iap.service.restorePurchases();
    await flush();
    h.iap.service.reset();
    h.iap.service.busy = true; // 새 계정의 다른 작업
    await vi.advanceTimersByTimeAsync(3100);
    await p;
    expect(h.iap.service.busy).toBe(true);
  });
});

describe('결제창에서 돌아왔는데 결과가 오지 않을 때(버튼 잠금 풀기)', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  async function buying(route: 'google' | 'apple') {
    const h = harness(route);
    h.routes['GET /iap/me'] = () => ({ accountToken: 'acct', products: [{ route, productId: 'pro', kind: 'subscription' }] });
    h.store.products = [route === 'apple' ? { productId: 'pro', kind: 'subscription', price: '$1', apple: { subscriptionPeriod: { unit: 'month', value: 1 } } } : storeProduct('pro')];
    await h.iap.service.start();
    await flush();
    await h.iap.service.buy({ route, productId: 'pro', kind: 'subscription', units: 0 }, { plan: h.iap.service.plans[0] });
    return h;
  }

  test('구글은 30초, 애플은 120초 뒤에 풀고 "결과를 받지 못했어요"', async () => {
    const g = await buying('google');
    g.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(29_000);
    expect(g.iap.service.busy).toBe(true);
    await vi.advanceTimersByTimeAsync(2000);
    expect([g.iap.service.busy, g.iap.service.lastResult, g.iap.service.lastMessage]).toEqual([false, 'retryLater', text('no_result')]);
    const a = await buying('apple');
    a.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(31_000);
    expect(a.iap.service.busy).toBe(true);
    await vi.advanceTimersByTimeAsync(90_000);
    expect(a.iap.service.busy).toBe(false);
  });

  test('구글은 풀기 전에 스토어에 물어 결제가 됐으면 서버에 내고 알린다', async () => {
    const g = await buying('google');
    g.routes['POST /iap/purchases'] = () => ok();
    g.store.unfinished = [{ productId: 'pro', proof: 'lost' }];
    g.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(31_000);
    expect([g.iap.service.lastResult, g.iap.service.lastMessage]).toEqual(['retryLater', text('unfinished_cleared')]);
    expect(g.iap.entitlements.has('pro')).toBe(true);
  });

  test('결과가 제때 오면 타이머는 아무것도 하지 않는다', async () => {
    const g = await buying('google');
    g.routes['POST /iap/purchases'] = () => ok();
    g.iap.service.onForeground();
    await g.iap.service.handleEvent(bought('purchased'));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(g.iap.service.lastResult).toBe('granted');
  });

  test('서버에 내는 중이면 풀지 않는다', async () => {
    const g = await buying('google');
    let release!: () => void;
    g.routes['POST /iap/purchases'] = () => new Promise((r) => { release = () => r(ok()); });
    g.iap.service.onForeground();
    void g.iap.service.handleEvent(bought('purchased'));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(g.iap.service.busy).toBe(true);
    release();
    await vi.advanceTimersByTimeAsync(1);
    expect(g.iap.service.lastResult).toBe('granted');
  });

  test('결제창을 띄우기 전(의도를 남기는 중)에는 풀지 않는다', async () => {
    const h = harness('google', () => '');
    h.routes['GET /iap/me'] = () => ({ accountToken: 'a', products: [{ route: 'google', productId: 'coins', kind: 'product', units: 1 }] });
    h.store.products = [storeProduct('coins', 'product')];
    await h.iap.service.refresh();
    h.routes['POST /iap/intent'] = () => new Promise(() => {}); // 끝나지 않는다
    void h.iap.service.buy(coins);
    await vi.advanceTimersByTimeAsync(10);
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(120_000);
    expect(h.iap.service.busy).toBe(true);
  });
});

describe('안드로이드: 제출이 실패한 구매를 앱이 켜진 채로 다시 내기', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  /** 통신이 끊긴 채 구매 이벤트가 와서 제출이 실패한 상태. online을 켜면 서버가 받아 준다 */
  async function offline(route: 'google' | 'apple' = 'google') {
    const h = harness(route);
    const state = { online: false };
    h.routes['GET /iap/me'] = () => ({ entitlements: [], products: [] });
    h.routes['POST /iap/purchases'] = () => {
      if (!state.online) throw new Error('network');
      return ok();
    };
    h.store.unfinished = [{ productId: 'pro', proof: 'tok' }]; // 스토어에는 아직 확인 안 된 구매가 남아 있다
    await h.iap.service.start();
    await vi.advanceTimersByTimeAsync(0);
    h.calls.length = 0;
    await h.iap.service.handleEvent(bought('purchased'));
    return { h, state, posts: () => bodiesOf(h, 'POST /iap/purchases').length };
  }

  test('onForeground: 실패한 구매가 있으면 1분 제한 없이 다시 내고, 지급되면 멈춘다', async () => {
    const { h, state, posts } = await offline();
    expect(posts()).toBe(1);
    h.iap.service.onForeground(); // 아직 통신이 안 된다
    await vi.advanceTimersByTimeAsync(0);
    expect(posts()).toBe(2);
    state.online = true;
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(0);
    expect(posts()).toBe(3);
    expect(h.iap.entitlements.has('pro')).toBe(true);
    h.iap.service.onForeground(); // 다 냈다: 1분 제한이 다시 걸린다
    await vi.advanceTimersByTimeAsync(0);
    expect(posts()).toBe(3);
  });

  test('앞으로 오는 일이 없어도 백오프(15초, 30초, ...)로 다시 낸다', async () => {
    const { h, state, posts } = await offline();
    await vi.advanceTimersByTimeAsync(14_000);
    expect(posts()).toBe(1);
    state.online = true;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(posts()).toBe(2);
    expect(h.iap.entitlements.has('pro')).toBe(true);
    await vi.advanceTimersByTimeAsync(600_000); // 다 냈으니 더 두드리지 않는다
    expect(posts()).toBe(2);
  });

  test('계속 실패해도 정해진 횟수(5번)까지만', async () => {
    const { posts } = await offline();
    await vi.advanceTimersByTimeAsync(3_600_000);
    expect(posts()).toBe(1 + 5);
  });

  test('제출 실패 뒤 스토어에는 이미 확인된 구매만 남음: 다시 내지 않고 /iap/me를 다시 읽어 권한이 반영된다', async () => {
    const { h, state, posts } = await offline();
    expect(h.iap.entitlements.has('pro')).toBe(false);
    // 통신이 끊긴 동안 서버가 스토어 알림으로 먼저 확인·지급을 끝냈다: 스토어에는 미확인 구매가 없다
    h.store.unfinished = [];
    state.online = true;
    h.routes['GET /iap/me'] = () => ({ entitlements: ['pro'], products: [] });
    h.calls.length = 0;
    let notified = 0;
    h.iap.service.subscribe(() => notified++);
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(0);
    expect(posts()).toBe(0);
    expect(bodiesOf(h, 'GET /iap/me').length).toBe(1);
    expect(h.iap.entitlements.has('pro')).toBe(true);
    expect(notified).toBeGreaterThan(0);
    h.iap.service.onForeground(); // 제출 실패가 없으니 다시 읽지 않는다
    await vi.advanceTimersByTimeAsync(0);
    expect(bodiesOf(h, 'GET /iap/me').length).toBe(1);
  });

  test('로그아웃하면 다시 내지 않는다', async () => {
    const { h, state, posts } = await offline();
    h.iap.service.reset();
    state.online = true;
    await vi.advanceTimersByTimeAsync(600_000);
    expect(posts()).toBe(1);
  });

  test('이미 내는 중이면 onForeground가 겹쳐 내지 않는다', async () => {
    const { h, state, posts } = await offline();
    state.online = true;
    let release!: () => void;
    h.routes['POST /iap/purchases'] = () => new Promise((r) => { release = () => r(ok()); });
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(0);
    h.iap.service.onForeground();
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(0);
    expect(posts()).toBe(2);
    release();
    await vi.advanceTimersByTimeAsync(0);
  });

  test('애플: 다시 내기 타이머를 걸지 않는다(스토어가 이벤트로 다시 준다)', async () => {
    const { h, posts } = await offline('apple');
    h.iap.service.onForeground();
    await vi.advanceTimersByTimeAsync(600_000);
    expect(posts()).toBe(1);
  });
});

describe('상태 알림과 정리', () => {
  test('상태가 바뀔 때만 새 스냅샷을 주고 구독자에게 알린다', async () => {
    const h = harness();
    const a = h.iap.service.getSnapshot();
    expect(h.iap.service.getSnapshot()).toBe(a);
    let calls = 0;
    const off = h.iap.service.subscribe(() => calls++);
    h.iap.service.reset();
    expect(calls).toBe(1);
    expect(h.iap.service.getSnapshot()).not.toBe(a);
    off();
    h.iap.service.reset();
    expect(calls).toBe(1);
  });

  test('clearResult: 진행 중이거나 결제 대기면 남기고, 아니면 비운다', () => {
    const { service: s } = harness().iap;
    s.lastResult = 'granted';
    s.lastMessage = 'x';
    s.clearResult();
    expect([s.lastResult, s.lastMessage]).toEqual([null, null]);
    s.lastResult = 'pending';
    s.clearResult();
    expect(s.lastResult).toBe('pending');
    s.lastResult = 'granted';
    s.busy = true;
    s.clearResult();
    expect(s.lastResult).toBe('granted');
  });

  test('start는 스토어 듣기를 앱 실행당 한 번만 하고, dispose가 해제한다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => ({});
    let on = 0;
    const o = h.store.onEvent;
    h.store.onEvent = (l) => (on++, o(l));
    await h.iap.service.start();
    await h.iap.service.start();
    expect(on).toBe(1);
    expect(h.store.listener).toBeDefined();
    h.iap.service.dispose();
    expect(h.store.listener).toBeUndefined();
  });

  test('스토어가 흘려 보낸 이벤트가 start 뒤 서비스까지 닿는다', async () => {
    const h = harness();
    h.routes['GET /iap/me'] = () => ({});
    h.routes['POST /iap/purchases'] = () => ok();
    await h.iap.service.start();
    h.store.listener!(bought('purchased'));
    await flush();
    expect(h.iap.entitlements.has('pro')).toBe(true);
  });
});
