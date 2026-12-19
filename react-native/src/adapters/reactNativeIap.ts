// react-native-iap(17.6.2, OpenIAP 기반) 어댑터.
//
// 타입은 17.6.2의 실제 타입 정의와 맞췄고, 예제 앱(example/)이 실제 모듈로 tsc를 통과한다(Metro 번들, Android 에뮬레이터 기동까지 확인).
// 스토어와 실제로 주고받는 동작(결제창, 거래 목록, 오류 코드가 실제로 오는지)은 실기기에서 돌려 본 적이 없고, 그런 곳은 "실기기에서 확인 필요"로 표시했다.
// 라이브러리를 직접 import하지 않고 모듈을 넘겨 받는다(아래 RnIapModule). 타입 검사와 시험이 라이브러리 없이 돈다.
//
//   import * as RNIap from 'react-native-iap';
//   import { Platform } from 'react-native';
//   const store = () => createReactNativeIapAdapter(RNIap, { platform: Platform.OS === 'ios' ? 'ios' : 'android' });
import {
  StoreUnfinishedExistsError,
  type StoreAdapter,
  type StoreEvent,
  type StoreOffer,
  type StoreProduct,
  type StoreTransaction,
} from '../store';

// 아래 타입은 react-native-iap 17.6.2의 타입 정의(lib/typescript/src/types.d.ts)를 보고 적은 것이다.
// 예제 앱(example/)이 실제 모듈(`import * as RNIap`)을 이 인터페이스에 그대로 넘겨 tsc를 돌리므로, 어긋나면 거기서 드러난다.

/** react-native-iap의 구매(Purchase) 중 필요한 칸만 */
export interface RnIapPurchase {
  id?: string;
  productId: string;
  /** 타입 정의 주석: "Unified purchase token (iOS JWS, Android purchaseToken)" */
  purchaseToken?: string | null;
  /** 'pending' | 'purchased' | 'unknown'. iOS는 늘 purchased */
  purchaseState?: string | null;
  isAcknowledgedAndroid?: boolean | null;
  /** 거래 시각(밀리초) */
  transactionDate?: number | null;
}

export interface RnIapError {
  code?: string;
  message?: string;
  productId?: string | null;
}

interface RnIapPricingPhase {
  billingPeriod: string;
  formattedPrice: string;
}

/** SubscriptionOffer(구독 제안). 구글 구독은 제안마다 한 줄 */
interface RnIapSubscriptionOffer {
  /** 타입 주석: iOS는 할인 ID, 안드로이드는 Play 제안의 offerId. 기본 요금제(제안 없음)일 때 값은 타입으로 알 수 없다 */
  id?: string;
  basePlanIdAndroid?: string | null;
  offerTokenAndroid?: string | null;
  pricingPhasesAndroid?: { pricingPhaseList?: RnIapPricingPhase[] | null } | null;
  displayPrice?: string;
}

/** Product / ProductSubscription 중 필요한 칸만. 17.x에는 예전 필드 subscriptionOfferDetailsAndroid, subscriptionInfoIOS가 없다 */
export interface RnIapProduct {
  id?: string;
  /** 타입에는 없다(예전 이름). 있으면 id보다 먼저 본다 */
  productId?: string;
  displayPrice?: string;
  subscriptionOffers?: RnIapSubscriptionOffer[] | null;
  /** iOS 구독 주기: 단위('day'|'week'|'month'|'year'|'empty')와 개수(문자열) */
  subscriptionPeriodUnitIOS?: string | null;
  subscriptionPeriodNumberIOS?: string | null;
}

type Sub = { remove(): void };

/** 구매 요청(RequestPurchaseProps)에서 어댑터가 채우는 칸만 */
interface RnIapRequestProps {
  request: {
    apple?: { sku: string; appAccountToken?: string | null; andDangerouslyFinishTransactionAutomatically?: boolean | null } | null;
    google?: {
      skus: string[];
      obfuscatedAccountId?: string | null;
      subscriptionOffers?: { sku: string; offerToken: string }[] | null;
    } | null;
  };
  type: 'in-app' | 'subs';
}

/** 어댑터가 쓰는 react-native-iap 함수들 */
export interface RnIapModule {
  initConnection(): Promise<boolean>;
  fetchProducts(args: { skus: string[]; type?: 'in-app' | 'subs' | 'all' | null }): Promise<RnIapProduct[] | null | undefined>;
  requestPurchase(args: RnIapRequestProps): Promise<unknown>;
  finishTransaction(args: { purchase: RnIapPurchase; isConsumable?: boolean | null }): Promise<unknown>;
  getAvailablePurchases(options?: { alsoPublishToEventListenerIOS?: boolean | null; onlyIncludeActiveItemsIOS?: boolean | null } | null): Promise<RnIapPurchase[]>;
  purchaseUpdatedListener(cb: (p: RnIapPurchase) => void): Sub;
  purchaseErrorListener(cb: (e: RnIapError) => void): Sub;
  /** iOS 전용 */
  getPendingTransactionsIOS?: () => Promise<RnIapPurchase[]>;
  showManageSubscriptionsIOS?: () => Promise<unknown>;
  /** 안드로이드 전용. 타입 주석: packageNameAndroid, skuAndroid 모두 "required on Android" */
  deepLinkToSubscriptions?: (args?: { skuAndroid?: string | null; packageNameAndroid?: string | null } | null) => Promise<unknown>;
  /** 열거형. UserCancelled의 값은 'user-cancelled' */
  ErrorCode?: { UserCancelled?: string; AlreadyOwned?: string };
  /** 스토어 계정의 나라(있는 판만). 없으면 키트는 나라를 모르는 채로 둔다 */
  getStorefront?(): Promise<string | null | undefined>;
}

export interface ReactNativeIapOptions {
  /** Platform.OS를 'ios' | 'android'로 */
  platform: 'ios' | 'android';
  /** 안드로이드 구독 관리 열기에 넘길 패키지 이름(타입 주석이 "required on Android"라 한다). 없으면 skuAndroid만 넘긴다 */
  androidPackageName?: string;
}

// 사용자가 결제창을 닫았을 때의 코드. 타입 정의의 ErrorCode.UserCancelled = 'user-cancelled'. 예전 표기도 함께 본다.
// 실제로 결제창을 닫을 때 이 코드가 오는지는 실기기에서 확인 필요
const cancelCodes = new Set(['user-cancelled', 'E_USER_CANCELLED', 'E_USER_CANCELED', 'UserCancelled', 'USER_CANCELLED']);
// 스토어가 "이미 가진 상품"으로 거절했을 때의 코드. 타입 정의의 ErrorCode.AlreadyOwned = 'already-owned'. 예전 표기도 함께 본다
const ownedCodes = new Set(['already-owned', 'E_ALREADY_OWNED', 'AlreadyOwned', 'ALREADY_OWNED']);

function normalizeUnit(u: string | undefined): 'day' | 'week' | 'month' | 'year' | null {
  const v = (u ?? '').toLowerCase();
  return v === 'day' || v === 'week' || v === 'month' || v === 'year' ? v : null;
}

function offersOf(p: RnIapProduct): StoreOffer[] {
  return (p.subscriptionOffers ?? []).map((o) => {
    const base = o.basePlanIdAndroid ?? '';
    return {
      basePlanId: base,
      // 실기기에서 확인 필요: 타입에는 offerId 칸이 없고 id만 있다. 기본 요금제일 때 id가 비거나 요금제 ID와 같다고 보고, 그 밖이면 제안이 붙은 것으로 본다(추정)
      offerId: o.id !== undefined && o.id !== '' && o.id !== base ? o.id : null,
      offerToken: o.offerTokenAndroid ?? '',
      phases: (o.pricingPhasesAndroid?.pricingPhaseList ?? []).map((ph) => ({ billingPeriod: ph.billingPeriod, formattedPrice: ph.formattedPrice })),
    };
  });
}

export function createReactNativeIapAdapter(iap: RnIapModule, options: ReactNativeIapOptions): StoreAdapter {
  const apple = options.platform === 'ios';
  const kinds = new Map<string, 'subscription' | 'product'>();
  const listeners = new Set<(e: StoreEvent) => void>();
  let connected: Promise<boolean> | undefined;
  let subs: Sub[] = [];

  const connect = () => (connected ??= iap.initConnection().catch(() => false));
  const emit = (e: StoreEvent) => {
    for (const l of [...listeners]) l(e);
  };
  const tx = (p: RnIapPurchase): StoreTransaction => ({ productId: p.productId, proof: p.purchaseToken ?? '', purchasedAt: p.transactionDate ?? null, needsFinish: apple, handle: p });

  function listen(): void {
    if (subs.length > 0) return;
    subs = [
      iap.purchaseUpdatedListener((p) => {
        // 문서(v14.7): 복원된 구매도 purchased로 온다. 복원인지는 키트가 restore 중인지로 안다
        emit({ ...tx(p), status: p.purchaseState === 'pending' ? 'pending' : 'purchased' });
      }),
      iap.purchaseErrorListener((err) => {
        const cancelled = (err.code !== undefined && err.code === iap.ErrorCode?.UserCancelled) || (err.code !== undefined && cancelCodes.has(err.code));
        const owned = err.code !== undefined && (err.code === iap.ErrorCode?.AlreadyOwned || ownedCodes.has(err.code));
        emit({ status: cancelled ? 'canceled' : 'error', productId: err.productId ?? '', proof: '', needsFinish: false, alreadyOwned: owned });
      }),
    ];
  }

  return {
    route: apple ? 'apple' : 'google',

    isAvailable: connect,

    async queryProducts(items) {
      const out: StoreProduct[] = [];
      for (const [type, kind] of [['subs', 'subscription'], ['in-app', 'product']] as const) {
        const skus = items.filter((i) => i.kind === kind).map((i) => i.productId);
        if (skus.length === 0) continue;
        for (const p of (await iap.fetchProducts({ skus, type })) ?? []) {
          const productId = p.productId ?? p.id ?? '';
          if (productId === '') continue;
          kinds.set(productId, kind);
          const period = normalizeUnit(p.subscriptionPeriodUnitIOS ?? undefined);
          out.push({
            productId,
            kind,
            price: p.displayPrice ?? '',
            ...(apple && kind === 'subscription' && period ? { apple: { subscriptionPeriod: { unit: period, value: Number(p.subscriptionPeriodNumberIOS ?? 0) || 0 } } } : {}),
            ...(!apple && kind === 'subscription' ? { google: { offers: offersOf(p) } } : {}),
            raw: p,
          });
        }
      }
      return out;
    },

    async purchase(req) {
      await connect();
      listen();
      const sku = req.product.productId;
      if (apple) {
        // 같은 상품에 끝내지 않은 거래가 있으면 새 결제를 시작하지 않는다(Flutter판이 StoreKit의 중복 오류로 알던 일).
        // 실기기에서 확인 필요: getPendingTransactionsIOS가 StoreKit 2의 Transaction.unfinished와 같은 목록을 주는지
        const pending = (await iap.getPendingTransactionsIOS?.()) ?? [];
        if (pending.some((p) => p.productId === sku)) throw new StoreUnfinishedExistsError();
      }
      const request: RnIapRequestProps['request'] = apple
        ? {
            // appAccountToken은 UUID 형식이어야 하고, 아니면 애플이 null로 돌려준다(타입 주석). 자동 끝내기를 끄고 키트가 직접 끝낸다
            apple: { sku, appAccountToken: req.accountToken, andDangerouslyFinishTransactionAutomatically: false },
          }
        : {
            // 타입 확정: 구글 계정 연결 값은 google.obfuscatedAccountId, 구독 제안은 google.subscriptionOffers[{sku, offerToken}]
            google: {
              skus: [sku],
              obfuscatedAccountId: req.accountToken,
              ...(!req.consumable && req.offerToken ? { subscriptionOffers: [{ sku, offerToken: req.offerToken }] } : {}),
            },
          };
      await iap.requestPurchase({ request, type: req.consumable ? 'in-app' : 'subs' });
      return true;
    },

    onEvent(listener) {
      listeners.add(listener);
      void connect().then(() => listen());
      return () => {
        listeners.delete(listener);
        if (listeners.size === 0) {
          for (const s of subs) s.remove();
          subs = [];
        }
      };
    },

    async getUnfinished() {
      await connect();
      if (apple) return ((await iap.getPendingTransactionsIOS?.()) ?? []).map(tx);
      // 안드로이드: 결제됐지만 확인(acknowledge)되지 않은 것. 실기기에서 확인 필요: isAcknowledgedAndroid 칸 이름과 값
      return (await iap.getAvailablePurchases())
        .filter((p) => p.purchaseState === 'purchased' && p.isAcknowledgedAndroid !== true)
        .map(tx);
    },

    async finish(t) {
      const purchase = t.handle as RnIapPurchase | undefined;
      if (!purchase) return;
      // 문서: finishTransaction({purchase, isConsumable}). 서버 응답 뒤에만 부른다
      await iap.finishTransaction({ purchase, isConsumable: kinds.get(t.productId) === 'product' });
    },

    async restore() {
      await connect();
      listen();
      // 문서: alsoPublishToEventListenerIOS를 켜면 복원된 구매가 구매 이벤트로도 온다. 실기기에서 확인 필요
      const list = await iap.getAvailablePurchases({ alsoPublishToEventListenerIOS: true, onlyIncludeActiveItemsIOS: true });
      // 안드로이드는 목록만 돌려주고 이벤트를 만들지 않는다. 키트가 같은 길로 처리하도록 복원 이벤트로 낸다
      if (!apple) for (const p of list) if (p.purchaseState === 'purchased') emit({ ...tx(p), status: 'restored' });
    },

    async openManageSubscriptions(productId) {
      // 애플: showManageSubscriptionsIOS(iOS 15 이상). 구글: deepLinkToSubscriptions({skuAndroid}). 실기기에서 확인 필요
      if (apple) await iap.showManageSubscriptionsIOS?.();
      else await iap.deepLinkToSubscriptions?.({ skuAndroid: productId, ...(options.androidPackageName ? { packageNameAndroid: options.androidPackageName } : {}) });
    },

    async countryCode() {
      return (await iap.getStorefront?.()) ?? '';
    },
  };
}
