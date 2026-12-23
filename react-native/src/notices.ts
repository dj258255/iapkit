// 결제 고지(서버 알림함 GET /iap/notices), 구매 내역(GET /iap/purchases), 연 구독 갱신 전 알림 시각.
// 법이 요구하는 것(거래 고지, 구매 내역, 갱신 전 고지)이라 어느 앱이든 데이터와 판단이 같다. 키트가 맡는다.
// 글(고지 문구 템플릿)과 화면, 기기 알림은 앱이 만든다.
import type { EntitlementStore, IapSubscription } from './entitlements';
import { IapApiError, IapSignedOut, type IapKit } from './kit';
import { int, isRecord, parseDate, str, type Json } from './util';

/** 창으로 한 번 띄우는 종류: 이용이 끊기거나(실패, 만료), 돈이 돌아가거나(환불, 넘김) 할 일이 있는 것 */
export const iapImportantNotices: ReadonlySet<string> = new Set(['payment_failed', 'billing_retry', 'expired', 'subscription_refunded', 'product_refunded', 'product_over_cap']);

/** 고지 한 건(서버 iap_notices 한 줄). 서버는 종류와 문구에 넣을 값(params)만 준다 */
export interface IapNotice {
  id: number;
  /** payment_failed, expired, subscription_refunded, product_refunded, product_over_cap,
   * renewal_upcoming, cancel_scheduled, purchase_done. 모르는 종류도 받아 둔다(앱이 글을 모르면 보이지 않는다) */
  kind: string;
  createdAt: Date | null;
  readAt: Date | null;
  params: Json;
}

export function parseNotice(j: unknown): IapNotice | null {
  if (!isRecord(j) || typeof j.kind !== 'string') return null;
  return {
    id: int(j.id) ?? 0,
    kind: j.kind,
    createdAt: parseDate(j.createdAt),
    readAt: parseDate(j.readAt),
    params: isRecord(j.params) ? { ...j.params } : {},
  };
}

export const noticeUnread = (n: IapNotice): boolean => n.readAt === null;
export const noticeRoute = (n: IapNotice): string => str(n.params.route);
export const noticeProductId = (n: IapNotice): string => str(n.params.productId);
/** 한 번 사는 상품의 대상과 수량(구독 고지에는 없다) */
export const noticeTarget = (n: IapNotice): string => str(n.params.target);
export const noticeUnits = (n: IapNotice): number => int(n.params.units) ?? 0;
/** params의 시각(graceUntil, expiresAt, revokedAt). 없거나 깨졌으면 null */
export const noticeDate = (n: IapNotice, key: string): Date | null => parseDate(n.params[key]);
/** 앱을 열었을 때 창으로도 한 번 띄우는 종류인지(꼭 읽어야 하는 것). 나머지는 알림함에만 둔다 */
export const noticeImportant = (n: IapNotice): boolean => iapImportantNotices.has(n.kind);

/** 알림함을 받지 못했다(통신 오류, 서버 오류). 이때는 아무것도 띄우지 않고 다음에 다시 본다.
 * 기기 기준으로 대신 띄우면 다음 실행에 같은 일이 알림함에서 안 읽음으로 다시 떠 두 번 보인다 */
export class IapNoticesUnavailable extends Error {
  constructor() {
    super('notices unavailable');
    this.name = 'IapNoticesUnavailable';
  }
}

/** 서버 알림함을 읽는다.
 * - 로그인하지 않았거나 서버가 없는 빌드(IapSignedOut), 알림함이 없는 예전 서버(404): null. 앱은 기기 기준으로 알릴 수 있다
 * - 그 밖의 실패: IapNoticesUnavailable */
export async function fetchIapNotices(kit: IapKit): Promise<IapNotice[] | null> {
  try {
    const res = await kit.call('GET', '/iap/notices');
    if (!isRecord(res) || !Array.isArray(res.notices)) return null;
    return res.notices.map(parseNotice).filter((n): n is IapNotice => n !== null);
  } catch (e) {
    if (e instanceof IapSignedOut) return null;
    if (e instanceof IapApiError && e.status === 404) return null;
    throw new IapNoticesUnavailable();
  }
}

/** 읽음으로 표시한다. ids가 없으면 전부. 실패해도 넘어간다(다음에 다시 안 읽음으로 보일 뿐이다) */
export async function markIapNoticesRead(kit: IapKit, entitlements: EntitlementStore, ids?: number[]): Promise<void> {
  try {
    const res = await kit.call('POST', '/iap/notices/read', ids === undefined ? { all: true } : { ids });
    if (isRecord(res) && typeof res.unread === 'number') entitlements.setUnread(Math.trunc(res.unread));
  } catch {
    // 넘어간다
  }
}

/** 앱을 열었을 때 창으로 띄울 고지: 안 읽은 중요한 것 가운데 가장 새것 하나. 한 번에 여러 창을 쌓지 않는다.
 * 띄운 것만 읽음으로 남기고(markIapNoticesRead([n.id])) 나머지는 알림함에 안 읽음으로 둔다. 닫은 고지는 다시 띄우지 않는다(다크패턴 규제).
 * known: 앱이 글을 만들 수 있는 고지인지. 글이 없는 고지를 고르면 빈 창이 뜬다 */
export function iapNoticeToShow(list: IapNotice[], known?: (n: IapNotice) => boolean): IapNotice | null {
  const unread = list.filter((n) => noticeUnread(n) && noticeImportant(n) && (known?.(n) ?? true));
  if (unread.length === 0) return null;
  unread.sort((a, b) => (b.createdAt?.getTime() ?? 0) - (a.createdAt?.getTime() ?? 0));
  return unread[0]!;
}

/** 구매 내역 한 줄(서버 원장). 날짜는 스토어가 준 시각 그대로 */
export interface IapHistoryItem {
  route: string;
  productId: string;
  /** subscription, product */
  kind: string;
  /** paid, revoked */
  state: string;
  purchasedAt: Date;
  revokedAt: Date | null;
  /** 일부만 환불됐을 때 돌려준 비율(1000분의 1퍼센트, 40% = 40000). 없으면 전액 환불이거나 환불이 아니다 */
  refundMilliPercent?: number | null;
  units: number;
  /** 일부만 환불된 한 번 사는 상품에 남은 수량 */
  unitsKept?: number | null;
  target: string;
  currency: string | null;
  /** 통화 1단위 = 1000인 정수(서버 D20) */
  priceMilli: number | null;
}

export function parseHistoryItem(j: unknown): IapHistoryItem | null {
  if (!isRecord(j)) return null;
  const purchasedAt = parseDate(j.purchasedAt);
  if (!purchasedAt) return null;
  return {
    route: str(j.route),
    productId: str(j.productId),
    kind: str(j.kind),
    state: str(j.state),
    purchasedAt,
    revokedAt: parseDate(j.revokedAt),
    refundMilliPercent: int(j.refundMilliPercent) ?? null,
    units: int(j.units) ?? 0,
    unitsKept: int(j.unitsKept) ?? null,
    target: str(j.target),
    currency: typeof j.currency === 'string' ? j.currency : null,
    priceMilli: int(j.priceMilli) ?? null,
  };
}

export const historyRefunded = (h: IapHistoryItem): boolean => h.state === 'revoked';
export const historyPartiallyRefunded = (h: IapHistoryItem): boolean => historyRefunded(h) && h.refundMilliPercent != null;

/** 금액: 서버가 가진 값을 통화 코드와 함께 그대로(환율·세금 계산을 하지 않는다). 없으면 null */
export function historyPrice(h: IapHistoryItem): string | null {
  const c = h.currency;
  const m = h.priceMilli;
  if (c === null || m === null) return null;
  const whole = Math.trunc(m / 1000);
  const frac = m % 1000;
  const digits = String(whole).replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  return frac === 0 ? `${digits} ${c}` : `${digits}.${String(frac).padStart(3, '0').replace(/0+$/, '')} ${c}`;
}

/** 구매 내역을 서버에서 읽는다. 실패하면 던진다(로그인하지 않음, 통신 실패, 서버 오류) */
export async function fetchIapPurchases(kit: IapKit): Promise<IapHistoryItem[]> {
  const res = await kit.call('GET', '/iap/purchases');
  const list = isRecord(res) && Array.isArray(res.purchases) ? res.purchases : [];
  return list.map(parseHistoryItem).filter((h): h is IapHistoryItem => h !== null);
}

/** 연 구독 갱신 며칠 전에 알리나(서버 IAP_RENEWAL_NOTICE_DAYS 기본값과 같다) */
export const iapRenewalNoticeDays = 14;

const dayMs = 86_400_000;

/** 연 구독 갱신 전 기기 알림을 걸 시각(기기 시각 그날 hour시). 걸지 않아야 하면 null.
 * - 대상: 연 구독, 이용 중, 자동 갱신 켜짐, 결제 실패 유예가 아님. 월 구독은 보내지 않는다
 * - 결제일까지 하루도 안 남았으면 알려도 해지할 틈이 없어 null
 * 알림을 거는 일(플러그인, 권한)은 앱이 한다 */
export function renewalReminderAt(sub: IapSubscription | null, now: Date, opts: { days?: number; hour?: number } = {}): Date | null {
  const days = opts.days ?? iapRenewalNoticeDays;
  const hour = opts.hour ?? 10;
  if (!sub || !sub.active || !sub.autoRenew || sub.period !== 'year') return null;
  const grace = sub.graceUntil;
  if (grace && grace.getTime() > sub.expiresAt.getTime()) return null;
  const day = new Date(sub.expiresAt.getTime() - days * dayMs);
  const at = new Date(day.getFullYear(), day.getMonth(), day.getDate(), hour);
  if (at.getTime() <= now.getTime() || sub.expiresAt.getTime() - at.getTime() < dayMs) return null;
  return at;
}
