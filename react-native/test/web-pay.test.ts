// Flutter판 test/iap_kit_test.dart의 '웹 결제' 묶음과 같은 항목.
import { beforeEach, describe, expect, test } from 'vitest';
import { createIap, iapParseWebReturn, iapWebErrorText, iapWebStatusOf, IapApiError, type Iap } from '../src';
import { memoryStorage } from './helpers';

describe('웹 결제', () => {
  let calls: { path: string; body: unknown }[];
  let reply: (path: string, body: Record<string, unknown>) => unknown;
  let iap: Iap;
  beforeEach(() => {
    calls = [];
    iap = createIap({
      enabled: true,
      storage: memoryStorage(),
      store: () => {
        throw new Error('스토어를 만들면 안 된다');
      },
      api: async (_m, path, body) => {
        calls.push({ path, body });
        return reply(path, (body ?? {}) as Record<string, unknown>);
      },
    });
  });

  test('돌아온 주소 읽기: 토스 성공 · 토스 실패 · Stripe · PortOne · 남의 주소', () => {
    const ok = iapParseWebReturn('app://pay/done?paymentKey=pk1&orderId=o_1&amount=4900&paymentType=NORMAL')!;
    expect([ok.orderId, ok.providerKey, ok.amount, ok.failed]).toEqual(['o_1', 'pk1', '4900', false]);
    expect(ok.params).toEqual({ paymentType: 'NORMAL' });
    const fail = iapParseWebReturn('app://pay/fail?code=PAY_PROCESS_CANCELED&message=%EC%B7%A8%EC%86%8C&orderId=o_1')!;
    expect([fail.failed, fail.code, fail.params.message]).toEqual([true, 'PAY_PROCESS_CANCELED', '취소']);
    const st = iapParseWebReturn('app://pay/done?o=o_2&s=cs_123')!;
    expect([st.orderId, st.providerKey]).toEqual(['o_2', 'cs_123']);
    const po = iapParseWebReturn('app://pay/done?paymentId=o_3&txId=t')!;
    expect([po.orderId, po.providerKey]).toEqual(['o_3', '']);
    expect(iapParseWebReturn('app://book/12')).toBeNull();
  });

  test('결제창 안에서 끝나는 공급자: 키를 저장했다가 돌아오면 확인하고, 지급되면 권한을 넣고 지운다', async () => {
    reply = (p) =>
      p === '/iap/web/checkout'
        ? { orderId: 'o_9', amount: 1050, currency: 'USD', checkout: { providerKey: 'cs_9', url: 'https://pay.example/cs_9' } }
        : { status: 'granted', orderId: 'o_9', entitlements: ['plus'] };
    const c = await iap.webPay.checkout({ route: 'stripe', productId: 'plus.year' });
    expect([c.url, c.providerKey, c.amount]).toEqual(['https://pay.example/cs_9', 'cs_9', 1050]);
    expect(await iap.webPay.openCount()).toBe(1);
    const r = await iap.webPay.handleReturn('app://pay/done?o=o_9&s=cs_9');
    expect(r!.status).toBe('granted');
    expect(iap.entitlements.has('plus')).toBe(true);
    expect(await iap.webPay.openCount()).toBe(0);
    expect(calls.at(-1)!.body).toEqual({ route: 'stripe', orderId: 'o_9', providerKey: 'cs_9' });
  });

  test('애플 외부 구매 토큰: 등록하고 받은 번호를 결제창에 넘긴다', async () => {
    reply = (p) => (p === '/iap/web/apple/tokens' ? { externalPurchaseId: 'ext_1', tokenType: '' } : { orderId: 'o_7', amount: 4900, currency: 'EUR', checkout: { url: 'https://pay.example/o_7' } });
    const id = await iap.webPay.sendAppleExternalToken('eyJ0b2tlbiI6MX0');
    expect(id).toBe('ext_1');
    expect(calls[0]).toEqual({ path: '/iap/web/apple/tokens', body: { token: 'eyJ0b2tlbiI6MX0' } });
    await iap.webPay.checkout({ route: 'stripe', productId: 'plus.year', target: '', externalPurchaseId: id });
    expect(calls[1]!.body).toEqual({ route: 'stripe', productId: 'plus.year', externalPurchaseId: 'ext_1' });
    await iap.webPay.checkout({ route: 'stripe', productId: 'plus.year', target: '', googleExternalToken: 'gtok' });
    expect(calls[2]!.body).toEqual({ route: 'stripe', productId: 'plus.year', googleExternalToken: 'gtok' });
  });

  test('결과 모름 · 통신 실패는 남겨 두고 resume이 다시 낸다. 실패는 지운다', async () => {
    let answer = 0;
    reply = () => {
      if (answer === 0) return { status: 'pending', orderId: 'o_5' };
      if (answer === 1) throw new Error('offline');
      return { status: 'already', orderId: 'o_5', entitlements: ['plus'] };
    };
    const r = await iap.webPay.handleReturn('app://pay/done?paymentKey=pk5&orderId=o_5&amount=4900', 'toss');
    expect(r!.status).toBe('pending');
    answer = 1;
    expect(await iap.webPay.resume()).toEqual([]);
    expect(await iap.webPay.openCount()).toBe(1);
    answer = 2;
    const done = await iap.webPay.resume();
    expect(done.map((d) => d.status)).toEqual(['already']);
    expect(calls.at(-1)!.body).toEqual({ route: 'toss', orderId: 'o_5', providerKey: 'pk5', amount: '4900' });
    expect(await iap.webPay.openCount()).toBe(0);

    reply = () => {
      throw new IapApiError(402, 'iap_payment_failed', '');
    };
    const f = await iap.webPay.handleReturn('app://pay/done?paymentKey=pk6&orderId=o_6&amount=4900', 'toss');
    expect([f!.status, f!.message]).toEqual(['failed', iap.kit.text('not_paid')]);
    expect(await iap.webPay.openCount()).toBe(0);
  });

  test('취소로 돌아오면 서버에 내지 않는다. 이미 가진 권한은 두 번 사지 않게 안내한다', async () => {
    reply = () => {
      throw new Error('부르면 안 됨');
    };
    const r = await iap.webPay.handleReturn('app://pay/fail?code=USER_CANCEL&orderId=o_7', 'toss');
    expect(r!.status).toBe('failed');
    expect(calls).toEqual([]);
    const e = new IapApiError(409, 'iap_already_entitled', '');
    expect([iapWebStatusOf(e), iapWebErrorText(iap.kit, e)]).toEqual(['rejected', iap.kit.text('already_entitled')]);
    expect(iapWebStatusOf(new IapApiError(409, 'iap_payment_in_progress', ''))).toBe('retryLater');
  });
  test('정기 결제: 등록 창 값을 받고, 돌아오면 카드 등록과 첫 결제를 낸다', async () => {
    const ref = 'ck_abcdefghijklmnopqrstuv';
    reply = (p) =>
      p === '/iap/web/billing/start'
        ? { customerRef: ref, params: { customerKey: ref, method: 'CARD' }, productId: 'plus.month', planId: '', period: 'month', amount: 9900, currency: 'KRW' }
        : { status: 'granted', orderId: 'b_1', entitlements: ['plus'] };
    const s = await iap.webBilling.start({ route: 'toss', productId: 'plus.month', termsVersion: '2026-12' });
    expect([s.customerRef, s.params.method, s.period, s.amount]).toEqual([ref, 'CARD', 'month', 9900]);
    expect(await iap.webBilling.handleReturn('app://bill/ok?customerKey=ck_other_xxxxxxxxxxxxxxxxx&authKey=a')).toBeNull();
    expect(await iap.webBilling.handleReturn('app://book/1')).toBeNull();
    const r = await iap.webBilling.handleReturn(`app://bill/ok?customerKey=${ref}&authKey=auth_1`);
    expect(r!.status).toBe('granted');
    expect(iap.entitlements.has('plus')).toBe(true);
    expect(calls.at(-1)!.body).toEqual({
      route: 'toss',
      productId: 'plus.month',
      customerRef: ref,
      params: { authKey: 'auth_1', customerKey: ref },
      termsVersion: '2026-12',
    });
    expect(await iap.webBilling.handleReturn(`app://bill/ok?customerKey=${ref}&authKey=auth_1`)).toBeNull();
  });

  test('정기 결제: 등록을 취소하면 서버에 내지 않고, 첫 결제 거절은 실패다', async () => {
    const ref = 'ck_abcdefghijklmnopqrstuv';
    reply = (p) => {
      if (p === '/iap/web/billing/start') return { customerRef: ref, params: {} };
      throw new IapApiError(402, 'iap_payment_failed', '');
    };
    await iap.webBilling.start({ route: 'toss', productId: 'plus.month', termsVersion: '1' });
    const n = calls.length;
    const c = await iap.webBilling.handleReturn('app://bill/fail?code=USER_CANCEL&message=x');
    expect([c!.status, calls.length]).toEqual(['failed', n]);
    await iap.webBilling.start({ route: 'toss', productId: 'plus.month', termsVersion: '1' });
    const f = await iap.webBilling.handleReturn(`app://bill/ok?customerKey=${ref}&authKey=a`);
    expect([f!.status, f!.message]).toEqual(['failed', iap.kit.text('not_paid')]);
  });

  test('정기 결제: 카드 · 구독 목록, 해지 · 카드 삭제 · 등록한 카드로 구독', async () => {
    reply = (p) => {
      if (p === '/iap/web/billing')
        return {
          cards: [{ id: 7, route: 'toss', cardLast4: '1234', cardIssuer: '61', inUse: true, createdAt: '2026-12-19T01:00:00Z' }],
          subscriptions: [
            {
              route: 'toss',
              originalId: 'ws_1',
              productId: 'plus.month',
              state: 'paid',
              expiresAt: '2027-01-19T01:00:00Z',
              graceUntil: null,
              autoRenew: true,
              nextChargeAt: '2027-01-18T01:00:00Z',
              cardId: 7,
            },
          ],
        };
      if (p === '/iap/web/billing/cancel') return { originalId: 'ws_1', autoRenew: false, expiresAt: '2027-01-19T01:00:00Z' };
      return null;
    };
    const l = await iap.webBilling.list();
    expect([l.cards[0]!.id, l.cards[0]!.last4, l.cards[0]!.inUse]).toEqual([7, '1234', true]);
    expect([l.subscriptions[0]!.originalId, l.subscriptions[0]!.autoRenew, l.subscriptions[0]!.graceUntil, l.subscriptions[0]!.cardId]).toEqual([
      'ws_1',
      true,
      null,
      7,
    ]);
    expect((await iap.webBilling.cancel('ws_1'))!.toISOString()).toBe('2027-01-19T01:00:00.000Z');
    expect(calls.at(-1)!.body).toEqual({ originalId: 'ws_1' });
    await iap.webBilling.deleteCard(7);
    expect(calls.at(-1)!.path).toBe('/iap/web/billing/cards/7');
    const w = await iap.webBilling.subscribeWithCard({ route: 'toss', productId: 'plus.month', cardId: 7, termsVersion: '1' });
    expect(w.status).toBe('pending');
    expect(calls.at(-1)!.body).toEqual({ route: 'toss', productId: 'plus.month', billingKeyId: 7, termsVersion: '1' });
  });
});
