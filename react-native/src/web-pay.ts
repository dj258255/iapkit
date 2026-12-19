// 스토어 밖 결제(웹 결제창)의 앱 쪽. Flutter판 lib/src/web_pay.dart와 같다. 서버 POST /iap/web/checkout · /iap/web/confirm과 짝이다.
//
// 키트는 브라우저를 열지 않는다. checkout으로 주문을 열고, 앱이 결제창(url 또는 params를 넣은 결제 페이지)을 연 뒤,
// 돌아온 주소(딥 링크)를 handleReturn에 넘긴다. resume은 앱을 켜거나 앞으로 올 때 부른다(결제 키를 받았는데 확인을 끝내지 못한 주문을 다시 낸다).
// 결제 키를 받기 전에 앱이 꺼진 주문은 다시 내지 않는다(서버의 대조 · 웹훅이 닫는다).
import type { EntitlementStore } from './entitlements';
import { IapApiError, type IapKit } from './kit';
import { isRecord, parseDate, queryOf, str, int, type Json } from './util';

export type IapWebStatus = 'granted' | 'already' | 'pending' | 'waitingDeposit' | 'failed' | 'rejected' | 'retryLater';

export interface IapWebResult {
  status: IapWebStatus;
  orderId: string;
  message: string;
  code: string;
  depositDue: Date | null;
}

export interface IapWebCheckout {
  route: string;
  orderId: string;
  /** 최소 단위 정수(KRW는 원, USD는 센트) */
  amount: number;
  currency: string;
  orderName: string;
  expiresAt: Date | null;
  /** 결제창 주소(Stripe · PayPal). 없으면 params를 결제창 SDK에 넘긴다 */
  url: string | null;
  providerKey: string;
  params: Record<string, string>;
}

export interface IapWebReturn {
  orderId: string;
  providerKey: string;
  amount: string | undefined;
  params: Record<string, string>;
  /** 결제창이 실패 · 취소로 돌아왔다 */
  failed: boolean;
  code: string;
}

const orderNames = ['orderId', 'order_id', 'o', 'paymentId'];
const keyNames = ['providerKey', 'key', 'paymentKey', 'session_id', 's', 'token', 'tid'];


/** 결제창이 돌아온 주소를 읽는다. 주문 번호가 없으면 null(이 키트의 주소가 아니다) */
export function iapParseWebReturn(url: string): IapWebReturn | null {
  const q = queryOf(url);
  const pick = (names: string[]) => {
    for (const n of names) {
      const v = q.get(n);
      if (v) return v;
    }
    return '';
  };
  const orderId = pick(orderNames);
  if (!orderId) return null;
  let providerKey = pick(keyNames);
  if (providerKey === orderId) providerKey = ''; // PortOne은 결제 번호가 주문 번호다
  const code = q.get('code') ?? '';
  const failed = (code !== '' && providerKey === '') || q.get('cancel') === '1' || q.get('status') === 'cancel' || q.get('status') === 'fail';
  const params: Record<string, string> = {};
  q.forEach((v, k) => {
    if (!orderNames.includes(k) && !keyNames.includes(k) && k !== 'amount' && k !== 'route') params[k] = v;
  });
  return { orderId, providerKey, amount: q.get('amount'), params, failed, code };
}

/** 서버 오류를 결과로 나눈다 */
export function iapWebStatusOf(e: IapApiError): IapWebStatus {
  switch (e.code) {
    case 'iap_payment_failed':
    case 'iap_order_closed':
      return 'failed';
    case 'iap_payment_in_progress':
    case 'iap_provider_unavailable':
    case 'iap_too_many':
      return 'retryLater';
  }
  if (e.status >= 500 || e.status === 429) return 'retryLater';
  return 'rejected';
}

/** 웹 결제 오류의 보일 문구 */
export function iapWebErrorText(kit: IapKit, e: IapApiError): string {
  switch (e.code) {
    case 'iap_already_entitled':
      return kit.text('already_entitled');
    case 'iap_amount_mismatch':
      return kit.text('amount_mismatch');
    case 'iap_payment_failed':
    case 'iap_order_closed':
      return kit.text('not_paid');
    case 'iap_sales_paused':
      return e.message || kit.text('sales_paused');
  }
  if (iapWebStatusOf(e) === 'retryLater') return kit.text('submit_failed');
  return e.message || kit.text('start_failed');
}

interface Saved {
  route: string;
  key: string;
  amount?: string;
  params?: Record<string, string>;
  at: string;
}

const openKey = 'iapkit.web.open';

export class IapWebPay {
  /** 결제 키를 받은 뒤 확인을 끝내지 못한 주문을 이만큼 지나도록 다시 낸다(ms) */
  static keepMs = 2 * 24 * 60 * 60 * 1000;

  constructor(
    private readonly kit: IapKit,
    private readonly entitlements: EntitlementStore,
    private readonly now: () => Date = () => new Date(),
  ) {}

  /** 서버에 주문을 연다. 실패하면 IapApiError를 던진다(문구는 iapWebErrorText) */
  /** 구독 상품은 공급자가 갱신하는 곳(Stripe)만 연다. 요금제가 여럿이면 planId로 고른다 */
  /**
   * 애플 외부 구매 안내로 연 결제면 sendAppleExternalToken이 준 externalPurchaseId를 넘긴다(서버가 애플에 보고).
   * 구글 대체 결제 · 외부 혜택이면 Play Billing Library가 준 externalTransactionToken을 googleExternalToken으로 넘긴다(서버가 구글에 보고)
   */
  async checkout(o: {
    route: string;
    productId: string;
    target?: string;
    method?: string;
    currency?: string;
    planId?: string;
    externalPurchaseId?: string;
    googleExternalToken?: string;
  }): Promise<IapWebCheckout> {
    const target = o.target ?? this.kit.defaultTarget();
    const res = await this.kit.call('POST', '/iap/web/checkout', {
      route: o.route,
      productId: o.productId,
      ...(target ? { target } : {}),
      ...(o.method ? { method: o.method } : {}),
      ...(o.currency ? { currency: o.currency } : {}),
      ...(o.planId ? { planId: o.planId } : {}),
      ...(o.externalPurchaseId ? { externalPurchaseId: o.externalPurchaseId } : {}),
      ...(o.googleExternalToken ? { googleExternalToken: o.googleExternalToken } : {}),
    });
    if (!isRecord(res)) throw new IapApiError(500, 'iap_bad_reply', '');
    const c = isRecord(res.checkout) ? res.checkout : {};
    const params: Record<string, string> = {};
    if (isRecord(c.params)) for (const [k, v] of Object.entries(c.params)) params[k] = str(v);
    const out: IapWebCheckout = {
      route: o.route,
      orderId: str(res.orderId),
      amount: int(res.amount) ?? 0,
      currency: str(res.currency),
      orderName: str(res.orderName),
      expiresAt: parseDate(res.expiresAt),
      url: str(c.url) || null,
      providerKey: str(c.providerKey),
      params,
    };
    if (out.providerKey) await this.remember(o.route, out.orderId, out.providerKey, undefined, {});
    return out;
  }

  /**
   * 애플 외부 구매 토큰(StoreKit ExternalPurchase · ExternalPurchaseCustomLink가 준 문자열)을 서버에 등록하고
   * externalPurchaseId를 돌려준다. 토큰은 네이티브 코드에서 받아 넘긴다. 결제를 하지 않았어도 보낸다(서버가 거래 없음을 보고)
   * 다른 계정의 토큰이면 409 iap_external_token_taken, 서버에서 꺼져 있으면 404
   */
  async sendAppleExternalToken(token: string): Promise<string> {
    const res = await this.kit.call('POST', '/iap/web/apple/tokens', { token });
    if (!isRecord(res)) throw new IapApiError(500, 'iap_bad_reply', '');
    return str(res.externalPurchaseId);
  }

  /** 결제창이 돌아온 주소를 처리한다. 이 키트의 주소가 아니면 null */
  async handleReturn(url: string, route?: string): Promise<IapWebResult | null> {
    const r = iapParseWebReturn(url);
    if (!r) return null;
    const saved = await this.saved();
    const rt = route || queryOf(url).get('route') || saved[r.orderId]?.route;
    if (!rt) return null;
    if (r.failed) {
      await this.forget(r.orderId);
      return this.result('failed', r.orderId, this.kit.text('not_paid'), r.code);
    }
    const key = r.providerKey || saved[r.orderId]?.key || '';
    if (key) await this.remember(rt, r.orderId, key, r.amount, r.params);
    return this.confirm({ route: rt, orderId: r.orderId, providerKey: key, amount: r.amount, params: r.params });
  }

  /** 서버에 확인을 낸다. 같은 주문을 여러 번 내도 한 번만 지급된다 */
  async confirm(o: { route: string; orderId: string; providerKey?: string; amount?: string; params?: Record<string, string> }): Promise<IapWebResult> {
    const params = o.params ?? {};
    try {
      const res = await this.kit.call('POST', '/iap/web/confirm', {
        route: o.route,
        orderId: o.orderId,
        ...(o.providerKey ? { providerKey: o.providerKey } : {}),
        ...(o.amount ? { amount: o.amount } : {}),
        ...(Object.keys(params).length ? { params } : {}),
      });
      const j: Json = isRecord(res) ? res : {};
      if (j.status === 'granted' || j.status === 'already') {
        this.entitlements.apply(j);
        await this.forget(o.orderId);
        return this.result(j.status, o.orderId);
      }
      if (j.status === 'waiting_deposit') {
        return { ...this.result('waitingDeposit', o.orderId, this.kit.text('waiting_deposit')), depositDue: parseDate(j.depositDue) };
      }
      return this.result('pending', o.orderId, this.kit.text('checking'));
    } catch (e) {
      if (e instanceof IapApiError) {
        const s = iapWebStatusOf(e);
        if (s !== 'retryLater') await this.forget(o.orderId);
        return this.result(s, o.orderId, iapWebErrorText(this.kit, e), e.code);
      }
      // 로그아웃(IapSignedOut)이나 통신 실패: 남겨 두고 resume이 다시 낸다
      return this.result('retryLater', o.orderId, this.kit.text('submit_failed'));
    }
  }

  /** 확인을 끝내지 못한 주문을 다시 낸다. 끝난 것(지급 · 실패 · 거절)의 결과를 준다 */
  async resume(): Promise<IapWebResult[]> {
    const saved = await this.saved();
    const out: IapWebResult[] = [];
    const now = this.now().getTime();
    for (const [orderId, s] of Object.entries(saved)) {
      const at = Date.parse(s.at);
      if (Number.isNaN(at) || now - at > IapWebPay.keepMs) {
        await this.forget(orderId);
        continue;
      }
      const r = await this.confirm({ route: s.route, orderId, providerKey: s.key, amount: s.amount, params: s.params });
      if (r.status !== 'pending' && r.status !== 'retryLater' && r.status !== 'waitingDeposit') out.push(r);
    }
    return out;
  }

  /** 확인을 기다리는 주문 수 */
  async openCount(): Promise<number> {
    return Object.keys(await this.saved()).length;
  }

  /** 로그아웃 · 계정 전환 때 비운다 */
  async clear(): Promise<void> {
    await this.kit.storage.remove(openKey).catch(() => {});
  }

  private result(status: IapWebStatus, orderId: string, message = '', code = ''): IapWebResult {
    return { status, orderId, message, code, depositDue: null };
  }

  private async saved(): Promise<Record<string, Saved>> {
    try {
      const raw = await this.kit.storage.get(openKey);
      if (!raw) return {};
      const j: unknown = JSON.parse(raw);
      return isRecord(j) ? (j as Record<string, Saved>) : {};
    } catch {
      return {};
    }
  }

  private async remember(route: string, orderId: string, key: string, amount: string | undefined, params: Record<string, string>): Promise<void> {
    const m = await this.saved();
    m[orderId] = {
      route,
      key,
      ...(amount ? { amount } : {}),
      ...(Object.keys(params).length ? { params } : {}),
      at: m[orderId]?.at ?? this.now().toISOString(),
    };
    await this.kit.storage.set(openKey, JSON.stringify(m)).catch(() => {});
  }

  private async forget(orderId: string): Promise<void> {
    const m = await this.saved();
    if (!(orderId in m)) return;
    delete m[orderId];
    await this.kit.storage.set(openKey, JSON.stringify(m)).catch(() => {});
  }
}
