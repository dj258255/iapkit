// 정기 결제(빌링키)의 앱 쪽. Flutter판 lib/src/web_billing.dart와 같다. 서버 /iap/web/billing/*과 짝이다(spec.md 16.6).
//
// start(약관을 보인 뒤) → 앱이 카드 등록 창(토스 requestBillingAuth)을 params로 연다 → 돌아온 주소를 handleReturn에 넘긴다.
// handleReturn이 카드를 등록하고 첫 회차를 결제한다. 이미 등록한 카드로 다시 구독하면 subscribeWithCard.
// 웹 구독은 애플 · 구글 구독 관리 화면에 보이지 않는다. 해지 · 카드 삭제 화면을 앱이 둔다(list · cancel · resume · deleteCard).
import type { EntitlementStore } from './entitlements';
import { IapApiError, type IapKit } from './kit';
import { isRecord, int, parseDate, queryOf, str, type Json } from './util';
import { iapWebErrorText, iapWebStatusOf, type IapWebResult, type IapWebStatus } from './web-pay';

export interface IapWebBillingStart {
  route: string;
  customerRef: string;
  /** 카드 등록 창(공급자 SDK)에 넣을 값. 토스: customerKey, method */
  params: Record<string, string>;
  productId: string;
  planId: string;
  /** 'month' · 'year' */
  period: string;
  /** 최소 단위 정수 */
  amount: number;
  currency: string;
}

export interface IapWebCard {
  id: number;
  route: string;
  last4: string;
  issuer: string;
  /** 자동 갱신 중인 구독이 쓰는 카드(지울 수 없다) */
  inUse: boolean;
  createdAt: Date | null;
}

export interface IapWebSubscription {
  route: string;
  originalId: string;
  productId: string;
  /** 'paid' · 'inactive' · 'revoked' */
  state: string;
  expiresAt: Date | null;
  /** 결제가 실패해 유예 중이면 유예 끝(카드를 바꾸라고 안내한다) */
  graceUntil: Date | null;
  autoRenew: boolean;
  nextChargeAt: Date | null;
  cardId: number | null;
  /** 'kit'(카드 정기 결제, 키트가 청구) · 'provider'(Stripe Billing처럼 공급자가 청구. 카드 관리는 공급자 화면) */
  renewedBy: string;
}

const pendingKey = 'iapkit.web.billing';

interface Pending {
  route: string;
  productId: string;
  planId: string;
  terms: string;
  ref: string;
}

export class IapWebBilling {
  constructor(
    private readonly kit: IapKit,
    private readonly entitlements: EntitlementStore,
  ) {}

  /** 카드 등록 창을 열 값을 받는다. termsVersion은 방금 보인 약관의 판(서버가 증적에 남긴다). 실패하면 IapApiError */
  async start(o: { route: string; productId: string; planId?: string; termsVersion: string }): Promise<IapWebBillingStart> {
    const res = await this.kit.call('POST', '/iap/web/billing/start', {
      route: o.route,
      productId: o.productId,
      ...(o.planId ? { planId: o.planId } : {}),
    });
    if (!isRecord(res)) throw new IapApiError(500, 'iap_bad_reply', '');
    const params: Record<string, string> = {};
    if (isRecord(res.params)) for (const [k, v] of Object.entries(res.params)) params[k] = str(v);
    const s: IapWebBillingStart = {
      route: o.route,
      customerRef: str(res.customerRef),
      params,
      productId: str(res.productId) || o.productId,
      planId: str(res.planId),
      period: str(res.period),
      amount: int(res.amount) ?? 0,
      currency: str(res.currency),
    };
    const p: Pending = { route: o.route, productId: s.productId, planId: s.planId, terms: o.termsVersion, ref: s.customerRef };
    await this.kit.storage.set(pendingKey, JSON.stringify(p)).catch(() => {});
    return s;
  }

  /** 카드 등록 창에서 돌아온 주소를 처리한다. 이 키트가 연 등록이 아니면 null */
  async handleReturn(url: string): Promise<IapWebResult | null> {
    const q = queryOf(url);
    const ref = q.get('customerKey') ?? '';
    const auth = q.get('authKey') ?? '';
    const code = q.get('code') ?? '';
    if (!ref && !code) return null;
    const p = await this.pending();
    if (!p || (ref && ref !== p.ref)) return null;
    if (!auth) {
      await this.clear();
      return this.result('failed', '', this.kit.text('not_paid'), code);
    }
    const r = await this.confirm({
      route: p.route,
      productId: p.productId,
      ...(p.planId ? { planId: p.planId } : {}),
      customerRef: ref,
      params: { authKey: auth, customerKey: ref },
      termsVersion: p.terms,
    });
    // 통신 실패면 남겨 둔다(다시 내도 서버가 이미 열었으면 iap_already_entitled로 막는다)
    if (r.status !== 'retryLater') await this.clear();
    return r;
  }

  /** 등록한 카드로 구독한다(창 없음) */
  subscribeWithCard(o: { route: string; productId: string; planId?: string; cardId: number; termsVersion: string }): Promise<IapWebResult> {
    return this.confirm({
      route: o.route,
      productId: o.productId,
      ...(o.planId ? { planId: o.planId } : {}),
      billingKeyId: o.cardId,
      termsVersion: o.termsVersion,
    });
  }

  /** 등록한 카드와 웹 구독 */
  async list(): Promise<{ cards: IapWebCard[]; subscriptions: IapWebSubscription[] }> {
    const res = await this.kit.call('GET', '/iap/web/billing');
    const j: Json = isRecord(res) ? res : {};
    const cards = (Array.isArray(j.cards) ? j.cards : []).filter(isRecord).map(
      (c): IapWebCard => ({
        id: int(c.id) ?? 0,
        route: str(c.route),
        last4: str(c.cardLast4),
        issuer: str(c.cardIssuer),
        inUse: c.inUse === true,
        createdAt: parseDate(c.createdAt),
      }),
    );
    const subscriptions = (Array.isArray(j.subscriptions) ? j.subscriptions : []).filter(isRecord).map(
      (s): IapWebSubscription => ({
        route: str(s.route),
        originalId: str(s.originalId),
        productId: str(s.productId),
        state: str(s.state),
        expiresAt: parseDate(s.expiresAt),
        graceUntil: parseDate(s.graceUntil),
        autoRenew: s.autoRenew === true,
        nextChargeAt: parseDate(s.nextChargeAt),
        cardId: int(s.cardId) ?? null,
        renewedBy: str(s.renewedBy) || 'kit',
      }),
    );
    return { cards, subscriptions };
  }

  /** 해지(자동 갱신 끄기). 만료일까지 이용한다. 만료 시각을 준다 */
  cancel(originalId: string): Promise<Date | null> {
    return this.autoRenew('cancel', originalId);
  }

  /** 해지 취소(만료 전에만) */
  resume(originalId: string): Promise<Date | null> {
    return this.autoRenew('resume', originalId);
  }

  /** 카드를 지운다. 자동 갱신 중인 구독이 쓰면 IapApiError(409, iap_billing_in_use) */
  async deleteCard(id: number): Promise<void> {
    await this.kit.call('DELETE', `/iap/web/billing/cards/${id}`);
  }

  /** 앱이 보인 동의 · 고지를 남긴다(kind: terms · recurring_notice · cancel · withdrawal) */
  async consent(o: { kind: string; version: string; ref?: string }): Promise<void> {
    await this.kit.call('POST', '/iap/web/consents', { kind: o.kind, version: o.version, ...(o.ref ? { ref: o.ref } : {}) });
  }

  /** 로그아웃 · 계정 전환 때 비운다 */
  async clear(): Promise<void> {
    await this.kit.storage.remove(pendingKey).catch(() => {});
  }

  private async autoRenew(what: 'cancel' | 'resume', originalId: string): Promise<Date | null> {
    const res = await this.kit.call('POST', `/iap/web/billing/${what}`, { originalId });
    return isRecord(res) ? parseDate(res.expiresAt) : null;
  }

  private async confirm(body: Json): Promise<IapWebResult> {
    try {
      const res = await this.kit.call('POST', '/iap/web/billing/confirm', body);
      const j: Json = isRecord(res) ? res : {};
      const order = str(j.orderId);
      if (j.status === 'granted' || j.status === 'already') {
        this.entitlements.apply(j);
        return this.result('granted', order);
      }
      // 202: 첫 회차의 결과를 아직 모른다. 서버 대조가 닫고, 권한은 다음 /iap/me에 반영된다
      return this.result('pending', order, this.kit.text('checking'));
    } catch (e) {
      if (e instanceof IapApiError) return this.result(iapWebStatusOf(e), '', iapWebErrorText(this.kit, e), e.code);
      return this.result('retryLater', '', this.kit.text('submit_failed'));
    }
  }

  private async pending(): Promise<Pending | null> {
    try {
      const raw = await this.kit.storage.get(pendingKey);
      if (!raw) return null;
      const j: unknown = JSON.parse(raw);
      return isRecord(j) ? (j as unknown as Pending) : null;
    } catch {
      return null;
    }
  }

  private result(status: IapWebStatus, orderId: string, message = '', code = ''): IapWebResult {
    return { status, orderId, message, code, depositDue: null };
  }
}
