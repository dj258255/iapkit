// 결제로 가진 것(구독이 주는 권한, 대상마다 산 수량)과 구독 상태. 기준은 서버(/iap/me)이고 여기는 사본이다.
// 서버에 닿지 못해도 지난번 값을 보여 주려고 기기에 남겨 둔다. 날짜는 스토어가 준 값을 그대로 쓰고 앱에서 더하지 않는다.
import type { IapKit } from './kit';
import { Observable, int, isRecord, parseDate, str, type Json } from './util';

const cacheKey = 'iap-status:v2';

export interface IapSubscription {
  /** 결제한 곳: apple, google */
  route: string;
  productId: string;
  planId: string;
  /** 서버가 스토어에서 받은 상태: paid, inactive, revoked */
  state: string;
  /** 지금 권한이 있는지(만료 전이거나 결제 실패 유예 중) */
  active: boolean;
  /** 자동 갱신이 켜져 있는지. 꺼져 있으면 해지 예약 */
  autoRenew: boolean;
  /** 스토어가 준 만료 시각. 자동 갱신이면 다음 결제일 */
  expiresAt: Date;
  /** 결제 실패 유예가 끝나는 시각(유예 중일 때만) */
  graceUntil: Date | null;
  /** 결제 주기: month, year. 서버가 모르면 빈 값 */
  period: string;
  /** 결제가 실패해 스토어가 다시 시도하는 중(권한 없음, 구독은 살아 있음). 해지할 수 있는 구독으로 보인다 */
  billingRetry?: boolean;
  /** 다음 결제일부터 바뀔 상품(애플 요금제 변경 예약). 바뀔 것이 없거나 자동 갱신이 꺼져 있으면 빈 값 */
  nextProductId?: string;
}

export function parseSubscription(j: unknown): IapSubscription | null {
  if (!isRecord(j)) return null;
  const expiresAt = parseDate(j.expiresAt);
  if (!expiresAt) return null;
  return {
    route: str(j.route),
    productId: str(j.productId),
    planId: str(j.planId),
    state: str(j.state),
    active: j.active === true,
    autoRenew: j.autoRenew === true,
    expiresAt,
    graceUntil: parseDate(j.graceUntil),
    period: str(j.period),
    billingRetry: j.billingRetry === true,
    nextProductId: str(j.nextProductId),
  };
}

/** 화면에 보일 상태(고지 문구 T11: 이용 중 / 해지 예약 / 결제 확인 필요) */
export function iapStatusLabel(kit: IapKit, sub: IapSubscription): string {
  if (!sub.active) return kit.text(sub.billingRetry ? 'status_check_payment' : 'status_inactive');
  const grace = sub.graceUntil;
  if (grace && grace.getTime() > sub.expiresAt.getTime()) return kit.text('status_check_payment');
  return kit.text(sub.autoRenew ? 'status_active' : 'status_canceling');
}

export interface IapProduct {
  route: string;
  productId: string;
  /** subscription 또는 product(한 번 사는 상품) */
  kind: string;
  /** 한 번 사는 상품이 대상에 더하는 수량 */
  units: number;
}

export function parseProduct(j: unknown): IapProduct | null {
  if (!isRecord(j) || typeof j.productId !== 'string') return null;
  return { route: str(j.route), productId: j.productId, kind: str(j.kind), units: int(j.units) ?? 0 };
}

/** 운영자 지급(서버 iap_grants): 스토어 결제 없이 운영자가 준 권한. 돈이 오가지 않아 해지할 것이 없다 */
export interface IapGrant {
  /** 주어진 권한 이름. 예: plus */
  entitlement: string;
  /** 끝나는 시각. null이면 기한이 없다 */
  expiresAt: Date | null;
  grantedAt: Date | null;
}

export function parseGrant(j: unknown): IapGrant | null {
  if (!isRecord(j) || typeof j.entitlement !== 'string') return null;
  return { entitlement: j.entitlement, expiresAt: parseDate(j.expiresAt), grantedAt: parseDate(j.grantedAt) };
}

/** 지급이 지금 유효한지(기한이 없거나 기한 전) */
export function iapGrantActive(g: IapGrant, now: Date): boolean {
  return g.expiresAt === null || now.getTime() < g.expiresAt.getTime();
}

/** 기기에 남긴 권한을 서버에 닿기 전까지 믿어도 되는지(오프라인 캐시).
 * 권한은 구독과 운영자 지급에서 온다. 지급이 하나라도 유효하면 믿는다.
 * 구독은 스토어가 준 만료 시각(유예 중이면 유예 끝)까지만 믿는다. 그 뒤 갱신됐는지는 서버만 안다.
 * 구독 정보도 지급도 없는 사본은 그대로 둔다(서버에 닿으면 바로 고쳐진다). 기한이 지난 지급만 있으면 믿지 않는다 */
export function iapCachedEntitlementsValid(subscription: IapSubscription | null, now: Date, grants: readonly IapGrant[] = []): boolean {
  if (grants.some((g) => iapGrantActive(g, now))) return true;
  if (!subscription) return grants.length === 0;
  const grace = subscription.graceUntil;
  const until = grace && grace.getTime() > subscription.expiresAt.getTime() ? grace : subscription.expiresAt;
  return now.getTime() < until.getTime();
}

export interface EntitlementSnapshot {
  entitlements: ReadonlySet<string>;
  unitsByTarget: Readonly<Record<string, number>>;
  capPerTarget: number;
  subscription: IapSubscription | null;
  grants: readonly IapGrant[];
  accountToken: string;
  products: readonly IapProduct[];
  routes: readonly string[];
  /** 스토어 밖 결제(PG)로 파는 상품과 금액(/iap/me의 web). PG가 꺼져 있으면 비어 있다 */
  webOffers: readonly IapWebOffer[];
  sales: boolean;
  seller: Readonly<Record<string, string>>;
  unreadNotices: number;
  loaded: boolean;
  has(entitlement: string): boolean;
  unitsFor(target: string): number;
  unitsTotal: number;
}

export class EntitlementStore extends Observable<EntitlementSnapshot> {
  /** 구독과 운영자 지급이 주는 권한 이름(서버 /iap/me의 entitlements) */
  entitlements: Set<string> = new Set();
  /** 대상마다 산 수량(서버 /iap/me의 unitsByTarget). 산 것이 있는 대상만 들어 있다. 대상이 없는 앱은 키가 '' */
  unitsByTarget: Record<string, number> = {};
  /** 대상 하나에서 살 수 있는 수량의 최대(서버 규칙). 0이면 상한이 없다 */
  capPerTarget = 0;
  subscription: IapSubscription | null = null;
  /** 지금 유효한 운영자 지급(서버 /iap/me의 grants). 권한(entitlements)에는 이미 들어 있다 */
  grants: IapGrant[] = [];
  /** 스토어에 넘기는 계정 연결 값(서버가 유저마다 발급한 UUID). 구독에 쓴다 */
  accountToken = '';
  products: IapProduct[] = [];
  routes: string[] = [];
  webOffers: IapWebOffer[] = [];
  /** 서버가 지금 새 구매를 받는지(/iap/me의 sales). false면 buy가 결제를 시작하지 않는다. 기기에 저장하지 않는다 */
  sales = true;
  /** 사업자 정보(서버 설정에서 온다). 키: name, owner, address, phone, email, bizNo, saleNo */
  seller: Record<string, string> = {};
  unreadNotices = 0;
  /** 서버에서 한 번이라도 받았는지 */
  loaded = false;

  constructor(
    private readonly kit: IapKit,
    private readonly now: () => Date = () => new Date(),
  ) {
    super();
  }

  has(entitlement: string): boolean {
    return this.entitlements.has(entitlement);
  }

  unitsFor(target: string): number {
    return this.unitsByTarget[target] ?? 0;
  }

  /** 그 권한의 운영자 지급. 없으면 null */
  grantFor(entitlement: string): IapGrant | null {
    return this.grants.find((g) => g.entitlement === entitlement) ?? null;
  }

  /** 모든 대상에서 산 수량의 합(환불이면 줄어든다) */
  get unitsTotal(): number {
    return Object.values(this.unitsByTarget).reduce((a, b) => a + b, 0);
  }

  protected buildSnapshot(): EntitlementSnapshot {
    const entitlements = new Set(this.entitlements);
    const unitsByTarget = { ...this.unitsByTarget };
    return {
      entitlements,
      unitsByTarget,
      capPerTarget: this.capPerTarget,
      subscription: this.subscription,
      grants: [...this.grants],
      accountToken: this.accountToken,
      products: [...this.products],
      routes: [...this.routes],
      webOffers: [...this.webOffers],
      sales: this.sales,
      seller: { ...this.seller },
      unreadNotices: this.unreadNotices,
      loaded: this.loaded,
      has: (e) => entitlements.has(e),
      unitsFor: (t) => unitsByTarget[t] ?? 0,
      unitsTotal: Object.values(unitsByTarget).reduce((a, b) => a + b, 0),
    };
  }

  /** 기기에 남긴 지난번 값을 읽는다(서버에 닿기 전 화면에 쓴다) */
  async restore(): Promise<void> {
    const raw = await this.kit.storage.get(cacheKey);
    if (raw === null || raw === undefined) return;
    try {
      const j: unknown = JSON.parse(raw);
      if (!isRecord(j)) throw new Error('not a map');
      this.apply(j, false);
      this.expireIfStale();
    } catch {
      // 사본이 깨졌으면 서버 값으로 다시 채운다
    }
  }

  /** 서버에 닿지 못할 때 부른다: 만료가 지난 사본의 권한은 서버 확인 전까지 끈다(오프라인으로 오래 켜 두어도 끝없이 쓰지 않게).
   * 서버에 닿으면 서버 값이 맞다(기기 시계가 틀린 사람이 돈 낸 기능을 잃지 않게 그때는 보지 않는다) */
  expireIfStale(): void {
    if (this.entitlements.size > 0 && !iapCachedEntitlementsValid(this.subscription, this.now(), this.grants)) {
      this.entitlements = new Set();
      this.notify();
    }
  }

  /** 서버 응답(/iap/me, /iap/purchases)을 반영한다. 응답에 없는 칸은 그대로 둔다 */
  apply(j: Json, save = true): void {
    if (Array.isArray(j.entitlements)) this.entitlements = new Set(j.entitlements.filter((e): e is string => typeof e === 'string'));
    if (isRecord(j.unitsByTarget)) {
      const next: Record<string, number> = {};
      for (const [k, v] of Object.entries(j.unitsByTarget)) if (typeof v === 'number' && v > 0) next[k] = Math.trunc(v);
      this.unitsByTarget = next;
    }
    if (typeof j.capPerTarget === 'number') this.capPerTarget = Math.trunc(j.capPerTarget);
    if ('subscription' in j) this.subscription = parseSubscription(j.subscription);
    if (Array.isArray(j.grants)) this.grants = j.grants.map(parseGrant).filter((g): g is IapGrant => g !== null);
    if (typeof j.accountToken === 'string') this.accountToken = j.accountToken;
    if (Array.isArray(j.products)) this.products = j.products.map(parseProduct).filter((p): p is IapProduct => p !== null);
    if (isRecord(j.seller)) {
      const next: Record<string, string> = {};
      for (const [k, v] of Object.entries(j.seller)) if (str(v).trim() !== '') next[k] = str(v).trim();
      this.seller = next;
    }
    if (typeof j.unreadNotices === 'number') this.unreadNotices = Math.trunc(j.unreadNotices);
    if (Array.isArray(j.routes)) this.routes = j.routes.map(str);
    if (Array.isArray(j.web)) this.webOffers = j.web.map(parseWebOffer).filter((o): o is IapWebOffer => o !== null);
    else if ('routes' in j) this.webOffers = []; // /iap/me인데 web이 없으면 PG가 꺼졌다
    if (typeof j.sales === 'boolean') this.sales = j.sales;
    this.loaded = true;
    if (save) {
      const copy = {
        entitlements: [...this.entitlements],
        unitsByTarget: this.unitsByTarget,
        capPerTarget: this.capPerTarget,
        ...('subscription' in j ? { subscription: j.subscription } : {}),
        ...(Array.isArray(j.grants) ? { grants: j.grants } : {}),
        ...(Object.keys(this.seller).length > 0 ? { seller: this.seller } : {}),
      };
      this.kit.storage.set(cacheKey, JSON.stringify(copy)).catch(() => {});
    }
    this.notify();
  }

  setUnread(n: number): void {
    if (this.unreadNotices === n) return;
    this.unreadNotices = n;
    this.notify();
  }

  /** 로그아웃·계정 전환 때 비운다 */
  async clear(): Promise<void> {
    this.entitlements = new Set();
    this.unitsByTarget = {};
    this.capPerTarget = 0;
    this.subscription = null;
    this.grants = [];
    this.accountToken = '';
    this.unreadNotices = 0;
    this.products = [];
    this.sales = true;
    this.loaded = false;
    await this.kit.storage.remove(cacheKey).catch(() => {});
    this.notify();
  }
}

/** 스토어 밖 결제로 파는 상품과 금액(서버 /iap/me의 web 한 줄). amount는 통화의 최소 단위 정수(KRW 4900, USD 999 = 9.99) */
export interface IapWebOffer {
  route: string;
  productId: string;
  currency: string;
  amount: number;
}

function parseWebOffer(v: unknown): IapWebOffer | null {
  if (!isRecord(v) || typeof v.amount !== 'number') return null;
  const route = str(v.route),
    productId = str(v.productId);
  if (!route || !productId) return null;
  return { route, productId, currency: str(v.currency), amount: Math.trunc(v.amount) };
}
