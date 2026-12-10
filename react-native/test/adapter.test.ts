// react-native-iap 어댑터: 가짜 모듈로 호출 모양과 변환만 본다. 실제 타입과의 대조는 example/의 tsc가 하고, 스토어는 쓰지 않았다(실기기 확인 전).
import { describe, expect, test } from 'vitest';
import { StoreUnfinishedExistsError, type StoreEvent } from '../src';
import { createReactNativeIapAdapter, type RnIapModule, type RnIapPurchase } from '../src/adapters/reactNativeIap';

function fakeModule(over: Partial<RnIapModule> = {}) {
  const calls: { fn: string; args: unknown }[] = [];
  let updated: ((p: RnIapPurchase) => void) | undefined;
  let errored: ((e: { code?: string; productId?: string | null }) => void) | undefined;
  const rec = <T>(fn: string, ret: T) => async (args?: unknown) => (calls.push({ fn, args }), ret);
  const mod: RnIapModule = {
    initConnection: rec('initConnection', true),
    fetchProducts: async (a) => (calls.push({ fn: 'fetchProducts', args: a }), []),
    requestPurchase: rec('requestPurchase', undefined),
    finishTransaction: rec('finishTransaction', true),
    getAvailablePurchases: rec('getAvailablePurchases', [] as RnIapPurchase[]),
    purchaseUpdatedListener: (cb) => ((updated = cb), { remove: () => calls.push({ fn: 'removeUpdated', args: null }) }),
    purchaseErrorListener: (cb) => ((errored = cb), { remove: () => calls.push({ fn: 'removeError', args: null }) }),
    getPendingTransactionsIOS: rec('getPendingTransactionsIOS', [] as RnIapPurchase[]),
    showManageSubscriptionsIOS: rec('showManageSubscriptionsIOS', []),
    deepLinkToSubscriptions: rec('deepLinkToSubscriptions', undefined),
    ...over,
  };
  return { mod, calls, fireUpdated: (p: RnIapPurchase) => updated?.(p), fireError: (e: { code?: string; productId?: string | null }) => errored?.(e) };
}
const tick = () => new Promise((r) => setTimeout(r, 0));

describe('애플', () => {
  test('구매 요청: appAccountToken을 싣고, 자동 끝내기를 끈다. 구독은 subs, 한 번 사는 상품은 in-app', async () => {
    const f = fakeModule();
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    const product = { productId: 'com.example.pro', kind: 'subscription' as const, price: '' };
    expect(await a.purchase({ product, accountToken: 'uuid-1', consumable: false })).toBe(true);
    await a.purchase({ product: { ...product, productId: 'com.example.coins', kind: 'product' }, accountToken: 'uuid-1', consumable: true });
    const reqs = f.calls.filter((c) => c.fn === 'requestPurchase').map((c) => c.args as { request: unknown; type: string });
    expect(reqs[0]).toEqual({ type: 'subs', request: { apple: { sku: 'com.example.pro', appAccountToken: 'uuid-1', andDangerouslyFinishTransactionAutomatically: false } } });
    expect(reqs[1]!.type).toBe('in-app');
  });

  test('같은 상품에 끝내지 않은 거래가 있으면 새 결제 대신 StoreUnfinishedExistsError', async () => {
    const f = fakeModule({ getPendingTransactionsIOS: async () => [{ productId: 'com.example.pro', purchaseToken: 'jws' }] });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    await expect(a.purchase({ product: { productId: 'com.example.pro', kind: 'subscription', price: '' }, accountToken: 'u', consumable: false })).rejects.toBeInstanceOf(StoreUnfinishedExistsError);
    expect(f.calls.some((c) => c.fn === 'requestPurchase')).toBe(false);
  });

  test('purchaseToken(JWS)가 증거가 되고, 끝내기는 원본 거래로 부른다', async () => {
    const f = fakeModule({ getPendingTransactionsIOS: async () => [{ productId: 'com.example.coins', purchaseToken: 'jws-1' }] });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    const [t] = await a.getUnfinished();
    expect(t).toMatchObject({ productId: 'com.example.coins', proof: 'jws-1', needsFinish: true });
    await a.queryProducts([]); // kind 기억 없음
    await a.finish(t!);
    expect(f.calls.find((c) => c.fn === 'finishTransaction')!.args).toMatchObject({ purchase: { purchaseToken: 'jws-1' }, isConsumable: false });
  });

  test('상품 조회: 구독 주기를 읽고, 한 번 사는 상품은 isConsumable로 끝낸다', async () => {
    const f = fakeModule({
      fetchProducts: async ({ type }) =>
        type === 'subs'
          ? [{ id: 's', displayPrice: '$1', subscriptionPeriodUnitIOS: 'month', subscriptionPeriodNumberIOS: '1' }]
          : [{ id: 'c', displayPrice: '$2' }],
    });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    const ps = await a.queryProducts([{ productId: 's', kind: 'subscription' }, { productId: 'c', kind: 'product' }]);
    expect(ps.map((p) => [p.productId, p.kind, p.price, p.apple?.subscriptionPeriod])).toEqual([['s', 'subscription', '$1', { unit: 'month', value: 1 }], ['c', 'product', '$2', undefined]]);
    await a.finish({ productId: 'c', proof: 'x', handle: { productId: 'c' } });
    expect(f.calls.find((c) => c.fn === 'finishTransaction')!.args).toMatchObject({ isConsumable: true });
  });

  test('구독 관리와 복원', async () => {
    const f = fakeModule();
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    await a.openManageSubscriptions();
    await a.restore('u');
    expect(f.calls.map((c) => c.fn)).toContain('showManageSubscriptionsIOS');
    expect(f.calls.find((c) => c.fn === 'getAvailablePurchases')!.args).toEqual({ alsoPublishToEventListenerIOS: true, onlyIncludeActiveItemsIOS: true });
  });
});

describe('구글', () => {
  test('구독 구매: 제안 토큰과 계정 연결 값(google.obfuscatedAccountId)을 싣는다. 한 번 사는 상품은 제안 없이', async () => {
    const f = fakeModule();
    const a = createReactNativeIapAdapter(f.mod, { platform: 'android' });
    await a.purchase({ product: { productId: 'sub', kind: 'subscription', price: '' }, offerToken: 'ot', basePlanId: 'monthly', accountToken: 'acct', consumable: false });
    expect(f.calls.find((c) => c.fn === 'requestPurchase')!.args).toEqual({
      type: 'subs',
      request: { google: { skus: ['sub'], obfuscatedAccountId: 'acct', subscriptionOffers: [{ sku: 'sub', offerToken: 'ot' }] } },
    });
    const g = fakeModule();
    await createReactNativeIapAdapter(g.mod, { platform: 'android' }).purchase({ product: { productId: 'c', kind: 'product', price: '' }, accountToken: 'acct', consumable: true });
    expect(g.calls.find((c) => c.fn === 'requestPurchase')!.args).toEqual({ type: 'in-app', request: { google: { skus: ['c'], obfuscatedAccountId: 'acct' } } });
  });

  test('상품 조회: 기본 요금제와 할인 제안을 구분해 담는다(subscriptionOffers)', async () => {
    const f = fakeModule({
      fetchProducts: async () => [
        {
          id: 'sub',
          subscriptionOffers: [
            { id: 'monthly', basePlanIdAndroid: 'monthly', offerTokenAndroid: 't1', pricingPhasesAndroid: { pricingPhaseList: [{ billingPeriod: 'P1M', formattedPrice: '$1' }] } },
            { id: 'intro', basePlanIdAndroid: 'monthly', offerTokenAndroid: 't2', pricingPhasesAndroid: { pricingPhaseList: [{ billingPeriod: 'P1M', formattedPrice: '$0' }, { billingPeriod: 'P1M', formattedPrice: '$1' }] } },
            { id: '', basePlanIdAndroid: 'yearly', offerTokenAndroid: 't3', pricingPhasesAndroid: { pricingPhaseList: [{ billingPeriod: 'P1Y', formattedPrice: '$10' }] } },
          ],
        },
      ],
    });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'android' });
    const [p] = await a.queryProducts([{ productId: 'sub', kind: 'subscription' }]);
    expect(p!.google!.offers.map((o) => [o.basePlanId, o.offerId, o.offerToken, o.phases.length])).toEqual([['monthly', null, 't1', 1], ['monthly', 'intro', 't2', 2], ['yearly', null, 't3', 1]]);
  });

  test('끝나지 않은 거래: 결제됐지만 확인되지 않은 것만. 앱은 끝내지 않는다는 점은 키트가 지킨다', async () => {
    const f = fakeModule({
      getAvailablePurchases: async () => [
        { productId: 'a', purchaseToken: 't-a', purchaseState: 'purchased', isAcknowledgedAndroid: false },
        { productId: 'b', purchaseToken: 't-b', purchaseState: 'purchased', isAcknowledgedAndroid: true },
        { productId: 'c', purchaseToken: 't-c', purchaseState: 'pending' },
      ],
    });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'android' });
    expect((await a.getUnfinished()).map((t) => [t.productId, t.proof, t.needsFinish])).toEqual([['a', 't-a', false]]);
  });

  test('복원은 목록을 restored 이벤트로 낸다. 구독 관리는 상품 ID로 연다', async () => {
    const f = fakeModule({ getAvailablePurchases: async () => [{ productId: 'a', purchaseToken: 't', purchaseState: 'purchased' }] });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'android' });
    const got: StoreEvent[] = [];
    a.onEvent((e) => got.push(e));
    await a.restore('u');
    expect(got.map((e) => [e.status, e.proof])).toEqual([['restored', 't']]);
    await a.openManageSubscriptions('sub');
    expect(f.calls.find((c) => c.fn === 'deepLinkToSubscriptions')!.args).toEqual({ skuAndroid: 'sub' });
    // 패키지 이름을 옵션으로 주면 함께 넘긴다(타입 주석이 안드로이드에서 필수라 한다)
    const g = fakeModule();
    await createReactNativeIapAdapter(g.mod, { platform: 'android', androidPackageName: 'com.example.iapkit' }).openManageSubscriptions('sub');
    expect(g.calls.find((c) => c.fn === 'deepLinkToSubscriptions')!.args).toEqual({ skuAndroid: 'sub', packageNameAndroid: 'com.example.iapkit' });
  });
});

describe('이벤트', () => {
  test('구매 갱신, 대기, 취소, 오류를 키트 이벤트로 바꾸고, 해제하면 리스너를 뗀다', async () => {
    const f = fakeModule();
    const a = createReactNativeIapAdapter(f.mod, { platform: 'ios' });
    const got: StoreEvent[] = [];
    const off = a.onEvent((e) => got.push(e));
    await tick();
    f.fireUpdated({ productId: 'p', purchaseToken: 'jws', purchaseState: 'purchased' });
    f.fireUpdated({ productId: 'p', purchaseToken: 't', purchaseState: 'pending' });
    f.fireError({ code: 'user-cancelled', productId: 'p' });
    f.fireError({ code: 'network-error' });
    expect(got.map((e) => [e.status, e.productId, e.proof, e.needsFinish])).toEqual([
      ['purchased', 'p', 'jws', true],
      ['pending', 'p', 't', true],
      ['canceled', 'p', '', false],
      ['error', '', '', false],
    ]);
    off();
    expect(f.calls.map((c) => c.fn).filter((x) => x.startsWith('remove'))).toEqual(['removeUpdated', 'removeError']);
  });

  test('모듈이 ErrorCode.UserCancelled를 주면 그 값으로 취소를 가린다', async () => {
    const f = fakeModule({ ErrorCode: { UserCancelled: 'my-cancel' } });
    const a = createReactNativeIapAdapter(f.mod, { platform: 'android' });
    const got: StoreEvent[] = [];
    a.onEvent((e) => got.push(e));
    await tick();
    f.fireError({ code: 'my-cancel' });
    expect(got[0]!.status).toBe('canceled');
  });

  test('연결에 실패하면 사용할 수 없음', async () => {
    const f = fakeModule({ initConnection: async () => { throw new Error('no billing'); } });
    expect(await createReactNativeIapAdapter(f.mod, { platform: 'android' }).isAvailable()).toBe(false);
  });
});
