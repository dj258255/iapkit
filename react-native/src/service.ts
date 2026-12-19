// 인앱결제(스토어 결제 창과 서버 검증 사이를 잇는다). Flutter판 service.dart를 옮긴 것.
//
// 흐름: 서버에서 계정 연결 값을 받는다 → 스토어 결제 → 스토어가 준 구매 증거를 서버에 낸다 → 서버가 지급했다고 답하면 거래를 끝낸다.
// - 지급 근거는 서버가 스토어에 다시 물어 받은 답이다. 앱은 증거를 전달만 한다.
// - 거래를 끝내는 것은 서버 응답 뒤다. 끝내지 않은 거래는 앱을 켤 때 스토어 어댑터에서 꺼내 다시 낸다.
// - 구매 증거: 애플은 스토어가 서명한 거래(StoreKit 2의 JWS), 구글은 구매 토큰.
// - 안드로이드의 확인(acknowledge·consume)은 서버가 한다. 앱은 finish를 부르지 않는다(서버가 거절한 구매를 앱이 확인해 버리지 않게).
import type { EntitlementStore } from './entitlements';
import { IapApiError, iapShouldFinish, type IapKit } from './kit';
import { iapPlansOf, type IapPlan } from './plan';
import { StoreUnfinishedExistsError, type StoreAdapter, type StoreEvent, type StoreProduct, type StoreRoute, type StoreTransaction } from './store';
import { Observable, isRecord, sleep, type Json } from './util';
import type { IapProduct } from './entitlements';

export type IapResult = 'granted' | 'already' | 'inactive' | 'pending' | 'rejected' | 'retryLater';

export interface IapServiceSnapshot {
  busy: boolean;
  loading: boolean;
  synced: boolean;
  lastResult: IapResult | null;
  lastMessage: string | null;
  details: Readonly<Record<string, StoreProduct>>;
  plans: readonly IapPlan[];
}

export interface IapServiceOptions {
  /** 결제창에서 돌아왔는데 스토어 결과가 오지 않을 때 버튼 잠금을 푸는 시간. 기본 애플 120초, 구글 30초 */
  busyTimeoutMs?: number;
  /** 복원할 것이 없으면 스토어가 아무것도 보내지 않는다. 그때까지 기다리는 시간. 기본 3초 */
  restoreWaitMs?: number;
  /** 안드로이드 다시 내기 사이의 최소 간격. 기본 1분 */
  resubmitMinIntervalMs?: number;
  /** 안드로이드: 서버에 내지 못한 구매를 앱이 켜진 동안 다시 내는 간격(실패 뒤 차례로). 기본 15, 30, 60, 120, 240초. 빈 배열이면 끈다 */
  retryDelaysMs?: number[];
  now?: () => Date;
}

interface Submitted {
  result: IapResult;
  finish: boolean;
  message: string | null;
}

const buyingKey = 'iap-buying:v1';

export class IapService extends Observable<IapServiceSnapshot> {
  private _store: StoreAdapter | undefined;
  private unsubscribe: (() => void) | undefined;
  private lastResubmit: Date | null = null;
  /** 결제창에서 돌아왔는데 스토어 결과가 오지 않을 때 버튼 잠금을 푸는 타이머 */
  private busyTimer: ReturnType<typeof setTimeout> | undefined;
  /** 스토어 결제창을 띄웠는지(띄우기 직전부터 결과를 받을 때까지). 서버에 결제 의도를 남기는 중에는 false라 타이머가 잠금을 풀지 않는다 */
  private sheetUp = false;
  /** 계정 세대. reset()마다 오른다. 비동기 일은 시작할 때 값을 잡아 두고, 끝났을 때 값이 다르면
   * (그사이 계정이 바뀌었으면) 앞 계정의 응답을 지금 계정의 상태에 넣지 않는다 */
  private epoch = 0;
  /** 한 번 사는 상품을 사려고 고른 대상. 구매 제출에 같이 보낸다(서버는 결제 의도의 대상을 먼저 본다) */
  private target: string | null = null;
  /** 결제 의도 번호(POST /iap/intent). 결제를 취소하거나 실패하면 바로 지운다. 결제 대기는 지우지 않는다. 제출하면 서버가 지운다 */
  private reservation: string | null = null;
  /** 지금 결제창을 띄운 상품(한 번 사는 상품). 예약 번호와 대상은 이 상품의 거래에만 붙인다 */
  private buying: string | null = null;
  private restoring = false;
  /** 지금 버튼을 잠근 결제의 상품(구독 포함) */
  private active: string | null = null;
  /** 이번 실행에서 결제 대기로 남은 상품. 대기 중에 같은 상품을 다시 사려다 스토어 창을 닫으면(구글 "Purchase already pending")
   * 취소 이벤트가 온다. 그때 대기 안내를 지우면 첫 결제가 사라진 것처럼 보여서, 다시 대기 안내를 보인다.
   * 결제가 끝나거나(구매·복원), 진행 중인 결제가 없을 때 그 상품의 취소·오류가 오면(대기 결제 자체가 끝남) 뺀다 */
  private pendingProducts = new Set<string>();
  /** 서버에 내는 중인 거래 수. 복원은 이것이 끝날 때까지 기다린다 */
  private submitting = 0;
  /** 안드로이드: 서버가 끝내도 된다고 답하지 않은 구매가 있을 수 있는지(통신 끊김, 서버 오류, 확인 중 등).
   * 이벤트는 같은 구매를 다시 주지 않아서, 앱이 켜진 채로는 앱이 직접 다시 내야 한다. 구글은 3일(시험 구매 3분) 안에 확인되지 않으면 환불한다.
   * 서버는 앱 제출이나 스토어 알림으로 거래를 알기 때문에, 다시 내지 못하면 알림에만 기대게 된다 */
  private unsent = false;
  /** 다시 내기 백오프 타이머와 지금까지 쓴 횟수. 앱이 켜져 있는 동안만 돈다.
   * 연결이 돌아온 것을 알려 주는 이벤트가 없어서(새 의존성을 넣지 않는다) 짧게 시작해 두 배씩 늘린다. 끝없이 두드리지 않고 배터리와 서버를 아낀다.
   * 다 쓰면 앱이 다시 앞으로 올 때(onForeground)나 다음 실행 때 이어서 본다 */
  private retryTimer: ReturnType<typeof setTimeout> | undefined;
  private retryCount = 0;
  /** 같은 거래를 동시에 두 번 내지 않게(스토어 이벤트와 다시 내기가 겹칠 때). 키: 상품 ID + 증거 */
  private inflight = new Set<string>();

  /** 결제·복원이 진행 중인지(버튼을 잠근다. 연타와 결제 중 계정 전환을 막는다) */
  busy = false;
  /** 스토어에서 상품과 가격을 받는 중인지 */
  loading = false;
  /** 이번 실행에서 서버 상태를 받았는지(기기에 남긴 지난번 값이 아니라) */
  synced = false;
  lastResult: IapResult | null = null;
  lastMessage: string | null = null;
  /** 스토어가 알려 준 상품(가격 문자열 포함). 키는 상품 ID */
  details: Record<string, StoreProduct> = {};
  /** 살 수 있는 구독 요금제(월간 먼저) */
  plans: IapPlan[] = [];

  private readonly now: () => Date;

  constructor(
    private readonly kit: IapKit,
    private readonly entitlements: EntitlementStore,
    private readonly options: IapServiceOptions = {},
  ) {
    super();
    this.now = options.now ?? (() => new Date());
  }

  // 스토어 어댑터는 실제로 쓸 때 처음 만든다(결제가 꺼진 빌드와 시험에서는 만들지 않는다)
  /** 스토어의 경로와 계정 나라(모르면 빈 값). 결제가 꺼진 빌드면 스토어를 만들지 않고 null */
  async storefront(): Promise<{ route: StoreRoute; country: string } | null> {
    if (!this.kit.enabled) return null;
    const s = this.store;
    let country = '';
    try {
      country = (await s.countryCode?.()) ?? '';
    } catch {
      // 스토어에 닿지 못하면 나라를 모른다
    }
    return { route: s.route, country: country.trim().toUpperCase() };
  }

  private get store(): StoreAdapter {
    return (this._store ??= this.kit.createStore());
  }

  private get isApple(): boolean {
    return this.store.route === 'apple';
  }

  private get busyTimeout(): number {
    return this.options.busyTimeoutMs ?? (this.isApple ? 120_000 : 30_000);
  }

  protected buildSnapshot(): IapServiceSnapshot {
    return {
      busy: this.busy,
      loading: this.loading,
      synced: this.synced,
      lastResult: this.lastResult,
      lastMessage: this.lastMessage,
      details: { ...this.details },
      plans: [...this.plans],
    };
  }

  /** 로그인한 뒤 첫 화면이 뜰 때(앱을 켤 때, 로그아웃 뒤 다시 로그인했을 때): 서버에서 지금 계정의 상태를 받는다.
   * 스토어의 거래를 듣는 일은 앱 실행당 한 번이고, 상태 받기는 계정마다 한다.
   * 끝나지 않은 거래는 어댑터에서 꺼내 서버에 다시 낸다(Flutter판은 iOS가 스트림으로 다시 받았다) */
  async start(): Promise<void> {
    if (!this.kit.enabled) return;
    if (!this.unsubscribe) {
      this.unsubscribe = this.store.onEvent((e) => {
        this.handleEvent(e).catch(() => {});
      });
    }
    await this.entitlements.restore();
    await this.refresh();
    void (this.isApple ? this.resubmitApple() : this.resubmitGoogle());
  }

  /** 앱이 다시 앞으로 올 때 앱이 부른다(React Native는 AppState의 'active'). 결제창에서 돌아온 경우와 안드로이드 다시 내기 */
  onForeground(): void {
    if (!this.kit.enabled || !this.unsubscribe) return;
    // 결제창에서 돌아왔다: 스토어 결과는 이벤트가 준다. 끝내 오지 않으면 버튼이 잠긴 채 남지 않게 지켜본다
    if (this.busy) {
      this.watchBusy();
      return;
    }
    if (this.isApple) return; // 애플: 끝내지 않은 거래는 스토어가 이벤트로 다시 준다
    // 안드로이드: 다시 앞으로 올 때도 묻는다(결제 대기가 앱 밖에서 끝난 경우 등)
    if (!this.unsent) {
      void this.resubmitGoogle();
      return;
    }
    // 내지 못한 구매가 있다: 1분 제한 없이 바로 다시 낸다. 백오프는 처음부터 다시 센다. 이미 내는 중이면 겹치지 않는다
    if (this.submitting > 0) return;
    clearTimeout(this.retryTimer);
    this.retryTimer = undefined;
    this.retryCount = 0;
    void this.resubmitGoogle(true);
  }

  /** unsent를 켜고 백오프 재시도를 건다. 이미 걸려 있으면 그대로 둔다 */
  private scheduleRetry(): void {
    this.unsent = true;
    const delays = this.options.retryDelaysMs ?? [15_000, 30_000, 60_000, 120_000, 240_000];
    if (this.retryTimer !== undefined || this.retryCount >= delays.length) return;
    const epoch = this.epoch;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = undefined;
      if (epoch !== this.epoch || !this.unsent) return; // 그사이 로그아웃했거나 이미 다 냈다
      if (this.submitting > 0) {
        this.scheduleRetry(); // 다른 제출이 도는 중이다. 겹치지 않게 다음 간격에 본다
        return;
      }
      void this.resubmitGoogle(true);
    }, delays[this.retryCount++]);
  }

  private clearRetry(): void {
    this.unsent = false;
    this.retryCount = 0;
    clearTimeout(this.retryTimer);
    this.retryTimer = undefined;
  }

  /** 결제창이 닫히고 앱이 앞으로 왔는데 busyTimeout 안에 스토어 결과가 오지 않으면 버튼 잠금을 푼다.
   * 결과가 늦게 와도 이벤트가 그대로 처리한다. 풀지 않는 때: 서버에 내는 중, 복원 중, 결제창을 띄우기 전.
   * 지금 결제의 대상·의도 번호는 지우지 않는다. 늦게 온 결제 결과가 그 대상으로 들어가야 한다 */
  private watchBusy(): void {
    clearTimeout(this.busyTimer);
    const epoch = this.epoch;
    this.busyTimer = setTimeout(async () => {
      const stale = () => !this.busy || epoch !== this.epoch || this.submitting > 0 || this.restoring || !this.sheetUp;
      if (stale()) return;
      // 안드로이드는 결과를 잃었을 수 있으니 구글에 직접 묻는다. 결제가 됐으면 여기서 서버에 낸다
      let message = this.kit.text('no_result');
      if (!this.isApple) {
        const r = await this.resubmitGoogle(true);
        if (epoch !== this.epoch || !this.busy) return;
        if (r.sent > 0) message = this.kit.text(r.left === 0 ? 'unfinished_cleared' : 'unfinished_left');
      }
      if (stale()) return;
      this.done('retryLater', message);
    }, this.busyTimeout);
  }

  /** 로그아웃·계정 전환 때 앞 계정의 값을 비운다. 특히 synced: 남아 있으면 새 계정의 상태를 받기 전에
   * 비워진 수량(0)으로 앱이 산 것을 닫는 일이 돈다. 스토어 듣기는 그대로 둔다(앱 실행당 한 번) */
  reset(): void {
    this.epoch++;
    this.pendingProducts.clear();
    // 앞 계정의 refresh가 아직 돌고 있어도 새 계정의 refresh가 돌 수 있게 푼다. 앞 계정의 응답은 세대가 달라 버린다
    this.loading = false;
    this.refreshAgain = false;
    this.synced = false;
    this.details = {};
    this.plans = [];
    this.busy = false;
    this.lastResult = null;
    this.lastMessage = null;
    this.buying = null;
    this.active = null;
    this.target = null;
    this.reservation = null;
    this.lastResubmit = null;
    this.clearRetry();
    clearTimeout(this.busyTimer);
    this.sheetUp = false;
    void this.clearBuying(); // 앞 계정의 결제다
    this.notify();
  }

  dispose(): void {
    clearTimeout(this.retryTimer);
    clearTimeout(this.busyTimer);
    this.unsubscribe?.();
    this.unsubscribe = undefined;
  }

  /** 안드로이드: 결제는 됐는데 서버가 아직 확인(소비)하지 못한 구매를 스토어에 물어 다시 낸다.
   * 이벤트는 앱이 떠 있을 때만 와서, 제출이 실패한 채 앱이 꺼지면 다시 오지 않는다. 3일 안에 확인하지 않으면 구글이 환불한다.
   * 복원(restore)으로 내지 않는다. 다른 계정의 구독을 이 계정으로 옮기지 않게.
   * force는 1분 제한을 건너뛴다(결제가 "이미 가진 상품"으로 실패했을 때).
   * sent는 서버에 낸 구매 수, left는 그중 서버가 끝내도 된다고 답하지 않은 수 */
  private async resubmitGoogle(force = false): Promise<{ sent: number; left: number }> {
    const now = this.now();
    const min = this.options.resubmitMinIntervalMs ?? 60_000;
    if (!force && this.lastResubmit && now.getTime() - this.lastResubmit.getTime() < min) return { sent: 0, left: 0 };
    this.lastResubmit = now;
    const epoch = this.epoch;
    let sent = 0;
    let left = 0;
    let queried = false;
    const wasUnsent = this.unsent; // 시작할 때 제출 실패가 남아 있었는지(끝에서 상태를 다시 읽을지 정한다)
    this.submitting++; // 내는 동안 복원과 잠금 타이머가 기다린다
    try {
      const unfinished = await this.store.getUnfinished();
      queried = true;
      for (const tx of unfinished) {
        if (epoch !== this.epoch) break; // 그사이 로그아웃했다. 앞 계정의 구매를 새 계정으로 내지 않는다
        const r = await this.submitGuarded(tx, false);
        if (!r) continue;
        sent++;
        if (!r.finish) left++;
      }
    } catch {
      // 스토어에 닿지 못했다. 내지 못한 구매가 있었다면 백오프로 다시 본다. 아니면 다음 실행에 본다
      if (this.unsent && epoch === this.epoch) this.scheduleRetry();
    } finally {
      this.submitting--;
    }
    // 스토어를 끝까지 보았고 남은 것이 없으면 다 냈다
    if (queried && left === 0 && epoch === this.epoch && this.submitting === 0) {
      this.clearRetry();
      // 제출이 실패했던 구매를 우리가 내지 않고 끝났다면, 서버가 스토어 알림(RTDN)으로 먼저 받아 확인·지급을 끝냈을 수 있다
      // (스토어에서 이미 확인됨이라 목록에 없다). 이때 EntitlementStore는 옛 상태라, 앱을 다시 켜기 전까지 권한이 안 보인다.
      // 낸 것이 있으면(sent > 0) 그 응답을 apply했으니 다시 읽지 않는다. 낸 것이 없는 경우로 좁힌다
      if (wasUnsent && sent === 0) void this.refreshAfterAcked();
    }
    return { sent, left };
  }

  /** 애플: 끝내지 않은 거래를 서버에 다시 내고, 끝내도 되는 것만 끝낸다.
   * 전부 끝냈으면 true. 하나라도 남았으면 false: 같은 상품은 그 거래가 끝날 때까지 새로 살 수 없다 */
  private async resubmitApple(): Promise<boolean> {
    let cleared = true;
    try {
      for (const tx of await this.store.getUnfinished()) {
        if (tx.proof === '') continue;
        const r = await this.submitGuarded(tx, false);
        if (!r) continue;
        if (r.finish) await this.store.finish(tx);
        else cleared = false;
      }
    } catch {
      // 스토어에 닿지 못했다. 앱을 다시 켜면 다시 낸다
      cleared = false;
    }
    return cleared;
  }

  /** 같은 거래가 이미 서버에 가는 중이면 null(그쪽이 처리한다) */
  private async submitGuarded(tx: StoreTransaction, restore: boolean): Promise<Submitted | null> {
    const key = `${tx.productId}\n${tx.proof}`;
    if (this.inflight.has(key)) return null;
    this.inflight.add(key);
    try {
      return await this.submit(tx, restore);
    } finally {
      this.inflight.delete(key);
    }
  }

  /** 이미 도는 refresh가 있으면 그 응답은 서버가 지급을 끝내기 전의 것일 수 있다: 끝난 뒤 한 번 더 읽도록 표시만 하고 돌아온다 */
  private refreshAgain = false;

  private async refreshAfterAcked(): Promise<void> {
    if (this.loading) {
      this.refreshAgain = true;
      return;
    }
    await this.refresh();
  }

  /** 서버에서 내 상태와 상품 목록을 받고, 스토어에서 그 상품의 가격을 받는다 */
  async refresh(): Promise<void> {
    if (!this.kit.enabled || this.loading) return;
    this.loading = true; // 여기서는 알리지 않는다(화면이 뜰 때 불린다). 끝날 때 알린다
    const epoch = this.epoch;
    try {
      try {
        const me = await this.kit.call('GET', '/iap/me');
        if (epoch !== this.epoch) return; // 그사이 로그아웃했다
        if (isRecord(me)) {
          this.entitlements.apply(me);
          this.synced = true;
        }
      } catch {
        // 서버에 닿지 못하면 지난번 값으로 둔다. 다만 만료가 지난 구독 권한은 끈다
        if (epoch === this.epoch) this.entitlements.expireIfStale();
        return;
      }
      const route = this.store.route;
      const wanted = this.entitlements.products.filter((p) => p.route === route);
      if (wanted.length === 0 || !(await this.store.isAvailable())) return;
      const items = [...new Map(wanted.map((p) => [p.productId, { productId: p.productId, kind: p.kind === 'subscription' ? ('subscription' as const) : ('product' as const) }])).values()];
      const res = await this.store.queryProducts(items);
      if (epoch !== this.epoch) return;
      this.details = Object.fromEntries(res.map((d) => [d.productId, d]));
      const subs = new Set(this.entitlements.products.filter((p) => p.kind === 'subscription').map((p) => p.productId));
      this.plans = res
        .filter((d) => subs.has(d.productId))
        .flatMap(iapPlansOf)
        .sort((a, b) => (a.period < b.period ? -1 : a.period > b.period ? 1 : 0));
    } catch {
      // 스토어에 닿지 못했다: 상품 없이 둔다
    } finally {
      // 세대가 바뀌었으면 loading은 reset이 이미 풀었고, 새 계정의 refresh가 다시 잡았을 수 있다. 건드리지 않는다
      if (epoch === this.epoch) {
        this.loading = false;
        this.notify();
        if (this.refreshAgain) {
          this.refreshAgain = false;
          void this.refresh();
        }
      }
    }
  }

  /** plan: 구독은 고른 요금제를 넘긴다(구글은 요금제마다 제안 토큰이 다르다)
   * target: 한 번 사는 상품이 붙을 대상(없으면 defaultTarget). 서버에 결제 의도로 남기고, 스토어에는 계정마다 하나인 계정 연결 값만 넘긴다 */
  async buy(product: IapProduct, opts: { plan?: IapPlan; target?: string } = {}): Promise<void> {
    const d = opts.plan?.product ?? this.details[product.productId];
    const once = product.kind !== 'subscription';
    if (this.busy) return;
    if (!this.entitlements.sales) {
      // 서버가 새 판매를 막아 뒀다. 결제창을 띄우지 않는다(띄우면 돈이 나간다). 다시 열렸는지는 받아 둔다
      this.done('rejected', this.kit.text('sales_paused'));
      void this.refresh();
      return;
    }
    if (!d || (!once && this.entitlements.accountToken === '')) {
      // 스토어 상품 정보나 계정 연결 값을 아직 받지 못했다. 말없이 끝내면 버튼이 고장 난 것처럼 보인다: 알리고 다시 받아 둔다
      this.couldNotStart();
      return;
    }
    this.setBusy(true);
    this.active = product.productId;
    const epoch = this.epoch;
    try {
      let account: string | null | undefined = this.entitlements.accountToken;
      if (once) {
        const to = opts.target ?? this.kit.defaultTarget();
        try {
          const t = await this.intent(to, product.units);
          // 기다리는 사이 로그아웃했다: 앞 계정의 결제를 새 계정 위에서 잇지 않는다. 버튼·결과는 reset이 이미 새로 했다
          if (epoch !== this.epoch) return;
          account = t?.token;
          this.reservation = t?.reservation ?? null;
        } catch (e) {
          if (e instanceof IapApiError) {
            if (e.code === 'iap_cap_full') {
              // 다른 기기에서 그사이 샀다. 결제창을 띄우지 않고 수량을 다시 받는다. 문구는 서버가 앱 규칙으로 정해 준다
              await this.refresh();
              this.done('rejected', e.message);
              return;
            }
            if (e.code === 'iap_sales_paused') {
              // 그사이 서버가 판매를 막았다. 결제창을 띄우지 않고 상태를 다시 받는다
              await this.refresh();
              this.done('rejected', e.message);
              return;
            }
            if (e.code === 'iap_target_busy') {
              // 실패가 아니라 앞 결제가 끝나기를 기다리는 상태다(이 기기의 결제 대기이거나 다른 기기의 결제). 오류처럼 보이지 않게 대기로 알린다
              this.done('pending', e.message);
              return;
            }
          }
          throw e;
        }
        this.target = to;
        this.buying = product.productId;
        void this.saveBuying();
      }
      if (!account) {
        this.failStart(); // 기기에 남긴 결제도 지운다. 남기면 뒤에 같은 상품의 옛 거래에 이번 대상이 붙는다
        return;
      }
      // 계정 연결 값을 스토어에 넘긴다(애플 appAccountToken, 구글 obfuscatedAccountId). 서버가 이 값으로 누구의 구매인지 본다
      this.sheetUp = true;
      // 결제창을 띄우지 못하면 false가 온다. 이때는 이벤트가 오지 않을 수 있어 여기서 끝낸다
      const started = await this.store.purchase({
        product: d,
        offerToken: opts.plan?.offerToken,
        basePlanId: opts.plan?.planId || undefined,
        accountToken: account,
        consumable: once,
      });
      if (!started) this.failStart();
    } catch (e) {
      // 애플: 같은 상품에 끝내지 않은 거래가 있으면 새 결제를 받지 않는다(서버가 404·503이라 앱이 끝내지 않은 거래).
      // 그 거래를 꺼내 서버에 다시 내고 결과대로 끝낸다
      if (this.isApple && e instanceof StoreUnfinishedExistsError) {
        void this.release();
        this.buying = null;
        this.target = null;
        void this.clearBuying();
        const cleared = await this.resubmitApple();
        this.done('retryLater', this.kit.text(cleared ? 'unfinished_cleared' : 'unfinished_left'));
        return;
      }
      this.failStart();
    }
  }

  /** 지금 결제가 취소·실패했다. 뒤에 같은 상품의 옛 거래를 다시 낼 때 이번 대상이 붙지 않게 비운다. 지금 결제였으면 true */
  private forgetBuying(productId: string): boolean {
    if (productId !== this.buying) return false;
    this.buying = null;
    this.target = null;
    void this.clearBuying();
    return true;
  }

  /** 다른 상품의 결제가 버튼을 잠그고 진행 중인지(복원 중은 아님). 애플은 앱을 켤 때 끝내지 않은 옛 거래를 한꺼번에 주는데,
   * 그 결과로 진행 중인 결제의 버튼을 풀면 연타로 두 번째 결제가 들어간다.
   * 안드로이드의 취소·오류 이벤트는 상품 ID가 빈 값으로 온다. 어느 상품인지 모르는 이벤트는 지금 결제의 것으로 본다 */
  private othersBusy(productId: string): boolean {
    if (!this.busy || this.restoring || this.active === null || productId === '' || this.active === productId) return false;
    // 구독끼리는 다른 상품으로 보지 않는다. 같은 스토어 계정이 이미 구독 중이면(다른 앱 계정에 연결된 구독 포함) 애플은 새로 고른 주기 대신
    // 지금 쓰는 구독의 거래를 돌려준다. 그 결과를 버리면 버튼이 잠긴 채 남는다. 구독은 한 그룹 안에서 바뀔 뿐 두 번 결제되지 않는다
    return !(this.isSubscription(this.active) && this.isSubscription(productId));
  }

  private isSubscription(productId: string): boolean {
    return this.entitlements.products.some((p) => p.productId === productId && p.kind === 'subscription');
  }

  /** 취소·오류 이벤트가 가리키는 상품. 상품 ID가 비었고 결제 중이면 지금 결제의 상품이다 */
  private eventProduct(e: StoreEvent): string {
    return e.productId === '' && this.busy && !this.restoring ? (this.active ?? '') : e.productId;
  }

  /** 결제를 시작할 수 없을 때(상품 정보를 받지 못함 등) 화면에 알린다. 상품과 권한은 다시 받아 둬 다음 시도가 되게 한다 */
  couldNotStart(): void {
    this.done('retryLater', this.kit.text('start_failed'));
    void this.refresh();
  }

  private failStart(): void {
    void this.release();
    this.buying = null;
    this.target = null;
    void this.clearBuying();
    this.done('retryLater', this.kit.text('start_failed'));
  }

  /** 한 번 사는 상품의 결제를 시작하기 직전에 서버에 결제 의도를 남긴다. 스토어에 넘길 계정 연결 값과 의도 번호를 받는다. 받지 못하면 null.
   * 상한에 닿았으면 409 iap_cap_full, 다른 기기가 결제 중이라 넘칠 수 있으면 409 iap_target_busy(IapApiError로 던진다) */
  async intent(target: string, units = 1): Promise<{ token: string; reservation: string | null } | null> {
    try {
      const res = await this.kit.call('POST', '/iap/intent', { ...(target !== '' ? { target } : {}), units });
      if (!isRecord(res) || typeof res.token !== 'string') return null;
      return { token: res.token, reservation: typeof res.reservation === 'string' ? res.reservation : null };
    } catch (e) {
      if (e instanceof IapApiError && (e.code === 'iap_cap_full' || e.code === 'iap_target_busy' || e.code === 'iap_sales_paused')) throw e;
      return null;
    }
  }

  /** 결제 의도를 지운다(결제를 취소·실패했을 때). 못 지워도 상한을 잡는 예약은 서버 규칙(Hold)이 지나면 풀리고, 의도는 Keep이 지나면 지워진다 */
  private async release(): Promise<void> {
    const r = this.reservation;
    this.reservation = null;
    if (r === null) return;
    try {
      await this.kit.call('POST', '/iap/intent/release', { reservation: r });
    } catch {
      // 넘어간다
    }
  }

  private async saveBuying(): Promise<void> {
    const product = this.buying;
    if (product === null) return;
    try {
      await this.kit.storage.set(buyingKey, JSON.stringify({ product, target: this.target, reservation: this.reservation }));
    } catch {
      // 넘어간다
    }
  }

  private async clearBuying(): Promise<void> {
    try {
      await this.kit.storage.remove(buyingKey);
    } catch {
      // 넘어간다
    }
  }

  /** 기기에 남긴 결제가 이 상품의 것이면 그 대상과 의도 번호. 없거나 다른 상품이면 null */
  private async savedBuying(productId: string): Promise<{ target: string | null; reservation: string | null } | null> {
    try {
      const raw = await this.kit.storage.get(buyingKey);
      if (raw === null || raw === undefined) return null;
      const m: unknown = JSON.parse(raw);
      if (!isRecord(m) || m.product !== productId) return null;
      return { target: typeof m.target === 'string' ? m.target : null, reservation: typeof m.reservation === 'string' ? m.reservation : null };
    } catch {
      return null;
    }
  }

  /** 구매 복원: 스토어가 이 스토어 계정의 구매를 다시 준다. 구독이 다른 계정에 있었으면 이 계정으로 옮겨진다 */
  async restorePurchases(): Promise<void> {
    if (this.busy) return;
    this.setBusy(true);
    this.restoring = true;
    try {
      await this.store.restore(this.entitlements.accountToken);
      // 복원할 것이 없으면 스토어가 아무것도 보내지 않는다. 잠깐 기다렸다가 끝낸다
      const epoch = this.epoch;
      await sleep(this.options.restoreWaitMs ?? 3000);
      // 받은 거래를 서버에 내는 중이면(느린 망) 끝날 때까지 기다린다(최대 30초). 먼저 "복원할 것이 없어요"를 보이지 않게
      for (let i = 0; i < 60 && this.submitting > 0 && epoch === this.epoch; i++) await sleep(500);
      // 그사이 계정이 바뀌었으면 새 계정의 작업을 끝내지 않는다
      if (this.busy && epoch === this.epoch) this.done(this.lastResult ?? 'inactive', this.lastMessage ?? this.kit.text('nothing_to_restore'));
    } catch {
      this.done('retryLater', this.kit.text('restore_failed'));
    } finally {
      this.restoring = false;
    }
  }

  /** 스토어가 구매 결과 한 건을 알려 줄 때(어댑터의 onEvent). 시험에서는 직접 부른다 */
  async handleEvent(e: StoreEvent): Promise<void> {
    switch (e.status) {
      case 'pending':
        // 결제가 아직 끝나지 않았다(편의점 결제, 보호자 승인 등). 끝나면 스토어가 다시 알려 주고 그때 서버에 낸다.
        // 결제 의도는 지우지 않는다. 앱을 닫아도 서버가 스토어 알림과 의도를 맞춰 대상을 찾는다.
        // 버튼을 풀어 화면을 떠날 수 있게 한다
        if (e.productId) this.pendingProducts.add(e.productId);
        if (!this.othersBusy(e.productId)) this.done('pending', this.kit.text('pending'));
        return;
      case 'canceled': {
        await this.finishQuietly(e);
        const product = this.eventProduct(e);
        // 대기 중인 상품을 다시 사려다 닫았다: 앞 결제는 그대로 기다리는 중이다. 진행 중인 결제가 없을 때 온 취소는 대기 결제 자체가 끝난 것이다
        const stillPending = this.busy && this.pendingProducts.has(product);
        if (!this.busy) this.pendingProducts.delete(product);
        // 지금 결제의 취소일 때만 의도를 푼다. 다른 상품의 옛 취소가 진행 중인 결제의 의도를 지우지 않게
        if (this.forgetBuying(product)) void this.release();
        if (!this.othersBusy(e.productId)) this.done(stillPending ? 'pending' : 'rejected', stillPending ? this.kit.text('pending') : null);
        return;
      }
      case 'error': {
        await this.finishQuietly(e);
        if (this.othersBusy(e.productId)) {
          if (this.forgetBuying(this.eventProduct(e))) void this.release();
          return;
        }
        // 안드로이드: 서버가 아직 소비하지 못한 같은 상품의 지난 구매가 있으면 구글이 새 결제를 "이미 가진 상품"으로 거절한다.
        // "결제가 이뤄지지 않았어요"만 보이면 돈이 나갔다고 오해한다. 바로 꺼내 서버에 다시 낸다.
        // 지금 결제의 대상·의도는 재제출이 끝난 뒤에 지운다. 먼저 지우면 지난 구매가 기본 대상으로 들어간다
        let message = this.kit.text('not_paid');
        const product = this.eventProduct(e);
        if (!this.busy) this.pendingProducts.delete(product);
        if (!this.isApple && !this.restoring) {
          const epoch = this.epoch;
          const r = await this.resubmitGoogle(true);
          if (epoch !== this.epoch) return; // 그사이 로그아웃했다. 새 계정의 버튼과 문구를 건드리지 않는다
          // 서버가 받아 끝낸 것만 "확인했어요"라고 한다. 남은 것이 있으면 아직 새로 살 수 없다고 알린다
          if (r.sent > 0) {
            message = this.kit.text(r.left === 0 ? 'unfinished_cleared' : 'unfinished_left');
          } else if (e.alreadyOwned) {
            // 다시 낼 구매가 없는데 구글이 "이미 가진 상품"이라 한다: 이미 확인된 구매가 이 구글 계정에 있다.
            // 대개 다른 앱 계정에 연결된 구독이다. 이 계정의 것이면 상태를 다시 읽어 보인다
            message = this.kit.text('owned_elsewhere');
            void this.refresh();
          }
        }
        if (this.forgetBuying(product)) void this.release();
        this.done('retryLater', message);
        return;
      }
      case 'purchased':
      case 'restored': {
        this.pendingProducts.delete(e.productId);
        const epoch = this.epoch;
        this.submitting++;
        let r: Submitted | null;
        try {
          r = await this.submitGuarded(e, this.restoring || e.status === 'restored');
        } finally {
          this.submitting--;
        }
        if (!r) return; // 같은 거래를 다시 내기가 처리하고 있다
        // 애플만 앱이 거래를 끝낸다. 안드로이드는 서버가 확인·소비한다
        if (r.finish && this.isApple && e.needsFinish) await this.store.finish(e);
        // 계정이 바뀌었으면 앞 계정의 결과 문구를 보이지 않는다. 다른 상품을 사는 중이면 그 결제의 버튼을 풀지 않는다
        if (epoch === this.epoch && !this.othersBusy(e.productId)) this.done(r.result, r.message);
      }
    }
  }

  /** 애플: 취소·오류로 끝난 거래는 앱이 끝낸다. 끝내기가 실패해도 뒤 처리는 이어 간다 */
  private async finishQuietly(e: StoreEvent): Promise<void> {
    if (!this.isApple || !e.needsFinish) return;
    try {
      await this.store.finish(e);
    } catch {
      // 넘어간다
    }
  }

  /** 구매 증거를 서버에 낸다. (결과, 거래를 끝내도 되는지, 사용자에게 보일 말) */
  private async submit(d: StoreTransaction, restore: boolean): Promise<Submitted> {
    const epoch = this.epoch;
    const r = await this.submitOnce(d, restore);
    // 안드로이드: 서버가 끝내도 된다고 답하지 않았으면 앱이 켜져 있는 동안 다시 낸다(이벤트는 다시 주지 않는다)
    if (!this.isApple && !r.finish && epoch === this.epoch) this.scheduleRetry();
    return r;
  }

  /** 방금 결제한 거래인지. 스토어가 준 거래 시각이 10분 안이면 그렇다. 시각을 모르면 지금 산 상품이라는 것만 믿는다.
   *  이미 구독 중인 상품을 다시 사려 할 때 스토어가 옛 거래를 돌려주는 경우를 새 결제로 보지 않으려는 것 */
  private justBought(d: StoreTransaction): boolean {
    if (d.purchasedAt == null) return true;
    return Math.abs(this.now().getTime() - d.purchasedAt) < 10 * 60 * 1000;
  }

  private async submitOnce(d: StoreTransaction, restore: boolean): Promise<Submitted> {
    const proof = d.proof;
    if (proof === '') return { result: 'retryLater', finish: false, message: this.kit.text('submit_failed') };
    const epoch = this.epoch;
    try {
      const current = d.productId === this.buying;
      // 대상과 의도 번호: 지금 산 상품이면 고른 것, 아니면 기기에 남긴 그 상품의 결제(앱이 꺼졌다 켜진 경우), 둘 다 없으면 기본 대상.
      // 서버는 의도 번호를 먼저 보고, 결제보다 뒤에 남긴 번호는 쓰지 않는다(옛 거래가 지금 결제의 번호를 가져가지 않게)
      let target = current ? this.target : null;
      let reservation = current ? this.reservation : null;
      let saved = false;
      if (!current) {
        const s = await this.savedBuying(d.productId);
        if (s) {
          target = s.target;
          reservation = s.reservation;
          saved = true;
        }
      }
      target ??= this.kit.defaultTarget();
      const res = await this.kit.call('POST', '/iap/purchases', {
        route: this.store.route,
        productId: d.productId,
        proof,
        restore,
        ...(target !== '' ? { target } : {}),
        ...(reservation !== null ? { reservation } : {}),
      });
      if (!isRecord(res)) {
        // 202: 결제가 아직 끝나지 않았다
        return { result: 'pending', finish: false, message: this.kit.text('checking') };
      }
      if (epoch !== this.epoch) {
        // 그사이 로그아웃했다. 서버는 앞 계정으로 처리를 마쳤으니 거래는 끝내고, 결과는 지금 계정의 상태에 넣지 않는다
        return { result: 'retryLater', finish: true, message: null };
      }
      this.entitlements.apply(res as Json);
      if (current) {
        this.reservation = null; // 서버가 제출을 처리하며 의도를 지웠다
        this.buying = null;
      }
      if (current || saved) void this.clearBuying();
      if (res.overCap === true) {
        // 다른 기기에서 먼저 상한까지 샀다. 이번 결제는 반영하지 않고 돌려준다(자세한 안내는 알림함과 창)
        return { result: 'granted', finish: true, message: this.kit.text('over_cap') };
      }
      const restoredMessage = restore ? this.kit.text('restored') : null;
      switch (res.status) {
        case 'already':
          // 지금 산 결제인데 already: 스토어 알림이 앱 제출보다 먼저 서버에 닿아 줄을 만들어 둔 것이다(지급은 같다).
          // 화면은 granted를 보고 결제 완료를 알리므로 새 결제로 돌려준다. 복원, 앱을 켤 때 다시 낸 옛 거래는 그대로 already
          if (current && !restore && this.justBought(d)) return { result: 'granted', finish: true, message: null };
          return { result: 'already', finish: true, message: restoredMessage };
        case 'inactive':
          return { result: 'inactive', finish: true, message: this.kit.text('expired') };
        default:
          return { result: 'granted', finish: true, message: restoredMessage };
      }
    } catch (e) {
      if (e instanceof IapApiError) {
        const finish = iapShouldFinish(e.status, e.code);
        return { result: finish ? 'rejected' : 'retryLater', finish, message: e.message };
      }
      return { result: 'retryLater', finish: false, message: this.kit.text('submit_failed') };
    }
  }

  private setBusy(v: boolean): void {
    this.busy = v;
    if (v) {
      // 새 작업을 시작한다: 이전 작업의 결과가 이번 결과처럼 보이지 않게 비운다(복원은 끝날 때 lastResult를 본다)
      this.lastResult = null;
      this.lastMessage = null;
    }
    this.notify();
  }

  /** 결제 화면·시트를 열 때: 이전 작업의 결과 문구가 처음부터 보이지 않게 비운다. 진행 중이면 그대로 둔다.
   * 결제 대기(pending)는 끝난 결과가 아니라 아직 기다리는 상태라 남긴다. 알리지 않는다 */
  clearResult(): void {
    if (this.busy || this.lastResult === 'pending') return;
    this.lastResult = null;
    this.lastMessage = null;
  }

  private done(r: IapResult, message: string | null): void {
    clearTimeout(this.busyTimer);
    this.sheetUp = false;
    this.busy = false;
    this.lastResult = r;
    this.lastMessage = message;
    this.notify();
  }
}
