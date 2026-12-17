// Flutter판의 '고지·구매 내역·갱신 시각' 묶음과 같은 항목.
import { describe, expect, test } from 'vitest';
import {
  createIap,
  fetchIapNotices,
  historyPrice,
  historyRefunded,
  IapApiError,
  IapNoticesUnavailable,
  IapSignedOut,
  iapNoticeToShow,
  noticeImportant,
  noticeRoute,
  noticeTarget,
  noticeUnits,
  noticeDate,
  parseNotice,
  renewalReminderAt,
  type IapSubscription,
} from '../src';
import { memoryStorage } from './helpers';

/** 길마다 돌려줄 것(값이나 던질 것). 없는 길은 404 */
function serve(routes: Record<string, (body: unknown) => unknown>) {
  return createIap({
    enabled: true,
    storage: memoryStorage(),
    store: () => {
      throw new Error('no store');
    },
    api: async (method, path, body) => {
      const f = routes[`${method} ${path}`];
      if (!f) throw new IapApiError(404, 'not_found', '');
      return f(body);
    },
  });
}
const n = (id: number, kind: string, at: string, read = false) =>
  parseNotice({ id, kind, createdAt: at, ...(read ? { readAt: at } : {}), params: { route: 'google', units: 2, target: 'x' } })!;

describe('알림함 읽기', () => {
  test('종류가 없거나 깨진 줄은 버린다', async () => {
    const iap = serve({ 'GET /iap/notices': () => ({ notices: [{ id: 1, kind: 'expired' }, { id: 2 }, '깨짐'] }) });
    expect((await iap.fetchNotices())!.map((x) => x.id)).toEqual([1]);
  });

  test('로그인 안 함과 예전 서버(404)는 null, 모양이 다른 응답도 null', async () => {
    expect(await serve({ 'GET /iap/notices': () => { throw new IapSignedOut(); } }).fetchNotices()).toBeNull();
    expect(await serve({}).fetchNotices()).toBeNull();
    expect(await serve({ 'GET /iap/notices': () => ({ notices: 'x' }) }).fetchNotices()).toBeNull();
    expect(await serve({ 'GET /iap/notices': () => null }).fetchNotices()).toBeNull();
  });

  test('그 밖의 실패는 IapNoticesUnavailable', async () => {
    await expect(serve({ 'GET /iap/notices': () => { throw new IapApiError(503, 'iap_unavailable', ''); } }).fetchNotices()).rejects.toBeInstanceOf(IapNoticesUnavailable);
    await expect(serve({ 'GET /iap/notices': () => { throw new Error('통신 실패'); } }).fetchNotices()).rejects.toBeInstanceOf(IapNoticesUnavailable);
    await expect(fetchIapNotices(serve({ 'GET /iap/notices': () => { throw new IapApiError(500, 'x', ''); } }).kit)).rejects.toBeInstanceOf(IapNoticesUnavailable);
  });
});

test('읽음 표시: 서버가 준 안 읽은 수를 반영하고, 실패는 넘어간다', async () => {
  let sent: unknown;
  const iap = serve({ 'POST /iap/notices/read': (b) => ({ unread: ((sent = b), 3) }) });
  await iap.markNoticesRead([7]);
  expect(sent).toEqual({ ids: [7] });
  expect(iap.entitlements.unreadNotices).toBe(3);
  await iap.markNoticesRead();
  expect(sent).toEqual({ all: true });
  await serve({}).markNoticesRead(); // 던지지 않는다
});

test('띄울 고지: 안 읽은 중요한 것 가운데 가장 새것 하나, 앱이 글을 모르는 것은 뺀다', () => {
  const list = [
    n(1, 'expired', '2027-01-01T00:00:00Z', true),
    n(2, 'payment_failed', '2027-01-02T00:00:00Z'),
    n(3, 'product_over_cap', '2027-01-03T00:00:00Z'),
    n(4, 'cancel_scheduled', '2027-01-04T00:00:00Z'), // 알림함에만
    n(5, 'something_new', '2027-01-05T00:00:00Z'),
  ];
  expect(iapNoticeToShow(list)!.id).toBe(3);
  expect(iapNoticeToShow(list, (x) => x.kind !== 'product_over_cap')!.id).toBe(2);
  expect(iapNoticeToShow([list[0]!, list[3]!, list[4]!])).toBeNull();
  expect(iapNoticeToShow([])).toBeNull();
  expect([noticeUnits(list[2]!), noticeTarget(list[2]!), noticeRoute(list[2]!), noticeImportant(list[2]!), noticeImportant(list[3]!)]).toEqual([2, 'x', 'google', true, false]);
});

test('고지의 params 시각: 없거나 깨졌으면 null', () => {
  const x = parseNotice({ kind: 'expired', params: { expiresAt: '2027-02-01T00:00:00Z', graceUntil: '깨짐' } })!;
  expect(noticeDate(x, 'expiresAt')?.toISOString()).toBe('2027-02-01T00:00:00.000Z');
  expect([noticeDate(x, 'graceUntil'), noticeDate(x, 'revokedAt'), x.id]).toEqual([null, null, 0]);
});

describe('구매 내역', () => {
  test('날짜가 없는 줄은 버리고, 금액은 통화 코드와 함께 그대로', async () => {
    const iap = serve({
      'GET /iap/purchases': () => ({
        purchases: [
          { route: 'apple', productId: 'coins', kind: 'product', state: 'paid', purchasedAt: '2026-11-19T03:00:00Z', units: 10, currency: 'USD', priceMilli: 1234500 },
          { route: 'google', productId: 'pro', kind: 'subscription', state: 'revoked', purchasedAt: '2026-11-19T03:00:00Z', revokedAt: '2026-11-20T03:00:00Z', currency: 'KRW', priceMilli: 3300000 },
          { purchasedAt: '날짜가 아님' },
          { route: 'google', productId: 'free', kind: 'product', state: 'paid', purchasedAt: '2026-11-21T03:00:00Z' },
        ],
      }),
    });
    const items = await iap.fetchPurchases();
    expect(items.length).toBe(3);
    expect([historyPrice(items[0]!), items[0]!.units, items[0]!.target, historyRefunded(items[0]!)]).toEqual(['1,234.5 USD', 10, '', false]);
    expect([historyPrice(items[1]!), historyRefunded(items[1]!), items[1]!.revokedAt?.toISOString()]).toEqual(['3,300 KRW', true, '2026-11-20T03:00:00.000Z']);
    expect(historyPrice(items[2]!)).toBeNull(); // 구글은 구매 조회에 금액을 주지 않는다
    await expect(serve({}).fetchPurchases()).rejects.toBeInstanceOf(IapApiError);
  });

  test('금액 모양: 소수는 끝의 0을 뗀다', async () => {
    const mk = (priceMilli: number) => serve({ 'GET /iap/purchases': () => ({ purchases: [{ purchasedAt: '2026-11-19T03:00:00Z', currency: 'USD', priceMilli }] }) }).fetchPurchases();
    expect(historyPrice((await mk(990))[0]!)).toBe('0.99 USD');
    expect(historyPrice((await mk(1005))[0]!)).toBe('1.005 USD');
    expect(historyPrice((await mk(1000000))[0]!)).toBe('1,000 USD');
  });
});

describe('갱신 전 알림 시각', () => {
  const sub = (o: Partial<IapSubscription> = {}): IapSubscription => ({
    route: 'google', productId: 'pro', planId: '', state: 'paid', active: true, autoRenew: true, expiresAt: new Date(2027, 2, 1, 9), graceUntil: null, period: 'year', billingRetry: false, ...o,
  });
  const now = new Date(2027, 0, 1);

  test('연 구독만, 며칠 전인지는 바꿀 수 있다', () => {
    expect(renewalReminderAt(sub(), now)).toEqual(new Date(2027, 1, 15, 10));
    expect(renewalReminderAt(sub(), now, { days: 30, hour: 9 })).toEqual(new Date(2027, 0, 30, 9));
    expect(renewalReminderAt(sub({ period: 'month' }), now)).toBeNull();
    expect(renewalReminderAt(sub({ autoRenew: false }), now)).toBeNull();
    expect(renewalReminderAt(sub(), now, { days: 0 })).toBeNull(); // 결제일까지 하루도 안 남으면 해지할 틈이 없다
  });

  test('이용 중이 아니거나 유예 중이거나 이미 지난 시각이면 null', () => {
    expect(renewalReminderAt(null, now)).toBeNull();
    expect(renewalReminderAt(sub({ active: false }), now)).toBeNull();
    expect(renewalReminderAt(sub({ graceUntil: new Date(2027, 2, 5) }), now)).toBeNull();
    expect(renewalReminderAt(sub({ graceUntil: new Date(2027, 1, 1) }), now)).toEqual(new Date(2027, 1, 15, 10)); // 유예가 만료보다 앞이면 유예가 아니다
    expect(renewalReminderAt(sub(), new Date(2027, 1, 16))).toBeNull();
  });
});
