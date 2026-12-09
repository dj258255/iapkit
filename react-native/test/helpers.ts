import { createIap, IapApiError, type Iap, type IapStorage, type StoreAdapter, type StoreEvent, type StoreProduct, type StoreRoute, type StoreTransaction, type StorePurchaseRequest } from '../src';

export function memoryStorage(): IapStorage & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    get: async (k) => data.get(k) ?? null,
    set: async (k, v) => void data.set(k, v),
    remove: async (k) => void data.delete(k),
  };
}

/** 가짜 스토어. 호출을 기록하고, 시험이 이벤트를 직접 흘려 넣는다 */
export class FakeStore implements StoreAdapter {
  listener: ((e: StoreEvent) => void) | undefined;
  products: StoreProduct[] = [];
  unfinished: StoreTransaction[] = [];
  purchases: StorePurchaseRequest[] = [];
  finished: StoreTransaction[] = [];
  restored = 0;
  managed = 0;
  available = true;
  purchaseResult: boolean | Error = true;
  restoreError: Error | undefined;
  constructor(readonly route: StoreRoute = 'google') {}
  isAvailable = async () => this.available;
  queryProducts = async (items: { productId: string }[]) => this.products.filter((p) => items.some((i) => i.productId === p.productId));
  purchase = async (req: StorePurchaseRequest) => {
    this.purchases.push(req);
    if (this.purchaseResult instanceof Error) throw this.purchaseResult;
    return this.purchaseResult;
  };
  onEvent = (l: (e: StoreEvent) => void) => {
    this.listener = l;
    return () => {
      this.listener = undefined;
    };
  };
  getUnfinished = async () => this.unfinished;
  finish = async (t: StoreTransaction) => void this.finished.push(t);
  restore = async () => {
    this.restored++;
    if (this.restoreError) throw this.restoreError;
  };
  openManageSubscriptions = async () => void this.managed++;
}

export interface Harness {
  iap: Iap;
  store: FakeStore;
  storage: ReturnType<typeof memoryStorage>;
  /** 서버 호출 기록: 'POST /iap/purchases' → 받은 본문들 */
  calls: { method: string; path: string; body: unknown }[];
  routes: Record<string, (body: unknown) => unknown>;
}

/** 길마다 돌려줄 것(값이나 던질 것)을 시험이 routes에 채운다. 없는 길은 404 */
export function harness(route: StoreRoute = 'google', defaultTarget?: () => string): Harness {
  const store = new FakeStore(route);
  const storage = memoryStorage();
  const calls: Harness['calls'] = [];
  const routes: Harness['routes'] = {};
  const iap = createIap(
    {
      enabled: true,
      storage,
      store: () => store,
      defaultTarget,
      api: async (method, path, body) => {
        calls.push({ method, path, body });
        const f = routes[`${method} ${path}`];
        if (!f) throw new IapApiError(404, 'not_found', '');
        return f(body);
      },
    },
  );
  return { iap, store, storage, calls, routes };
}

export const bought = (status: StoreEvent['status'], o: Partial<StoreEvent> = {}): StoreEvent => ({ status, productId: 'pro', proof: 'proof-1', ...o });
export const bodiesOf = (h: Harness, key: string) => h.calls.filter((c) => `${c.method} ${c.path}` === key).map((c) => c.body as Record<string, unknown>);
