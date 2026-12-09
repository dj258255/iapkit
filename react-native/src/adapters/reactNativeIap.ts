// react-native-iap(v14.7 이상, OpenIAP 기반) 어댑터.
//
// 이 파일은 실기기에서 돌려 본 적이 없다. 공식 문서(hyochan.github.io/react-native-iap, openiap.dev)에서 확인한 이름만 썼고,
// 문서로 확정하지 못한 호출은 "실기기에서 확인 필요"로 표시했다.
// 라이브러리를 직접 import하지 않고 모듈을 넘겨 받는다(아래 RnIapModule). 타입 검사와 시험이 라이브러리 없이 돌고,
// 앱이 쓰는 버전의 모듈을 그대로 넣으면 된다. 아래 모듈 모양은 문서를 읽고 적은 것이라 실제 타입과 어긋나면 앱의 타입 검사에서 드러난다.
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

/** 문서에서 확인한 react-native-iap의 구매 모양(필요한 칸만) */
export interface RnIapPurchase {
  id?: string;
  productId: string;
  /** 문서(openiap Purchase): iOS는 서명된 거래(JWS), 안드로이드는 구매 토큰 */
  purchaseToken?: string | null;
  /** 'pending' | 'purchased' | 'unknown'(안드로이드). iOS는 늘 purchased */
  purchaseState?: string | null;
  isAcknowledgedAndroid?: boolean | null;
}

export interface RnIapError {
  code?: string;
  message?: string;
  productId?: string | null;
}

/** 문서에서 확인한 SubscriptionOffer(새 필드) */
interface RnIapSubscriptionOffer {
  id?: string;
  basePlanIdAndroid?: string | null;
  offerTokenAndroid?: string | null;
  pricingPhasesAndroid?: { pricingPhaseList?: RnIapPricingPhase[] | null } | null;
  displayPrice?: string;
}

interface RnIapPricingPhase {
  billingPeriod: string;
  formattedPrice: string;
}

/** 안드로이드 구독 제안(예전 필드 subscriptionOfferDetailsAndroid, 문서에서 deprecated) */
interface RnIapOfferDetail {
  basePlanId: string;
  offerId?: string | null;
  offerToken?: string;
  /** 실기기에서 확인 필요: 새 이름이 offerTokenAndroid일 수 있다 */
  offerTokenAndroid?: string;
  pricingPhases?: { pricingPhaseList?: RnIapPricingPhase[] | null } | null;
}

export interface RnIapProduct {
  id?: string;
  productId?: string;
  displayPrice?: string;
  subscriptionOfferDetailsAndroid?: RnIapOfferDetail[] | null;
  subscriptionOffers?: RnIapSubscriptionOffer[] | null;
  /** 실기기에서 확인 필요: 애플 구독 주기를 담는 칸 이름과 단위 표기(MONTH, month 등) */
  subscriptionInfoIOS?: { subscriptionPeriod?: { unit?: string; value?: number } | null } | null;
}

type Sub = { remove(): void };

/** 어댑터가 쓰는 react-native-iap 함수들. 이름은 공식 문서(core methods, listeners, iOS specific)에서 확인한 것 */
export interface RnIapModule {
  initConnection(): Promise<boolean>;
  fetchProducts(args: { skus: string[]; type: 'in-app' | 'subs' }): Promise<RnIapProduct[] | null | undefined>;
  requestPurchase(args: { request: Record<string, unknown>; type: 'in-app' | 'subs' }): Promise<unknown>;
  finishTransaction(args: { purchase: RnIapPurchase; isConsumable?: boolean }): Promise<unknown>;
  getAvailablePurchases(options?: { alsoPublishToEventListenerIOS?: boolean; onlyIncludeActiveItemsIOS?: boolean }): Promise<RnIapPurchase[]>;
  purchaseUpdatedListener(cb: (p: RnIapPurchase) => void): Sub;
  purchaseErrorListener(cb: (e: RnIapError) => void): Sub;
  /** iOS 전용 */
  getPendingTransactionsIOS?: () => Promise<RnIapPurchase[]>;
  showManageSubscriptionsIOS?: () => Promise<unknown>;
  /** 안드로이드 전용 */
  deepLinkToSubscriptions?: (args: { skuAndroid?: string }) => Promise<void>;
  /** 문서에 enum 이름만 있고 값은 없다. 있으면 쓴다 */
  ErrorCode?: { UserCancelled?: string };
}

export interface ReactNativeIapOptions {
  /** Platform.OS를 'ios' | 'android'로 */
  platform: 'ios' | 'android';
  /** 안드로이드 구매 요청에서 계정 연결 값을 싣는 칸 이름. 문서가 버전마다 다르게 나온다
   * (v14.7.4 전후로 'obfuscatedAccountIdAndroid'가 'google' 안의 'obfuscatedAccountId'로 바뀐 것으로 보인다).
   * 'both'는 둘 다 실어 보낸다. 실기기에서 확인 필요 */
  androidAccountField?: 'obfuscatedAccountId' | 'obfuscatedAccountIdAndroid' | 'both';
}

// 사용자가 결제창을 닫았을 때의 코드. 문서에는 ErrorCode.UserCancelled라는 이름만 있고 값이 없어 몇 가지를 함께 본다. 실기기에서 확인 필요
const cancelCodes = new Set(['user-cancelled', 'E_USER_CANCELLED', 'UserCancelled', 'USER_CANCELLED']);

function normalizeUnit(u: string | undefined): 'day' | 'week' | 'month' | 'year' | null {
  const v = (u ?? '').toLowerCase();
  return v === 'day' || v === 'week' || v === 'month' || v === 'year' ? v : null;
}

function offersOf(p: RnIapProduct): StoreOffer[] {
  // 예전 필드(subscriptionOfferDetailsAndroid)에는 offerId가 있어 할인·체험 제안을 가릴 수 있다. 문서에서 deprecated라 새 필드로 되돌린다
  if (p.subscriptionOfferDetailsAndroid && p.subscriptionOfferDetailsAndroid.length > 0) {
    return p.subscriptionOfferDetailsAndroid.map((o) => ({
      basePlanId: o.basePlanId,
      offerId: o.offerId ?? null,
      offerToken: o.offerToken ?? o.offerTokenAndroid ?? '',
      phases: (o.pricingPhases?.pricingPhaseList ?? []).map((ph) => ({ billingPeriod: ph.billingPeriod, formattedPrice: ph.formattedPrice })),
    }));
  }
  return (p.subscriptionOffers ?? []).map((o) => ({
    basePlanId: o.basePlanIdAndroid ?? '',
    // 실기기에서 확인 필요: 새 필드에는 offerId 칸이 없고 id만 있다. id가 요금제 ID와 다르면 제안이 붙은 것으로 본다(추정)
    offerId: o.id !== undefined && o.id !== o.basePlanIdAndroid ? o.id : null,
    offerToken: o.offerTokenAndroid ?? '',
    phases: (o.pricingPhasesAndroid?.pricingPhaseList ?? []).map((ph) => ({ billingPeriod: ph.billingPeriod, formattedPrice: ph.formattedPrice })),
  }));
}

export function createReactNativeIapAdapter(iap: RnIapModule, options: ReactNativeIapOptions): StoreAdapter {
  const apple = options.platform === 'ios';
  const accountField = options.androidAccountField ?? 'both';
  const kinds = new Map<string, 'subscription' | 'product'>();
  const listeners = new Set<(e: StoreEvent) => void>();
  let connected: Promise<boolean> | undefined;
  let subs: Sub[] = [];

  const connect = () => (connected ??= iap.initConnection().catch(() => false));
  const emit = (e: StoreEvent) => {
    for (const l of [...listeners]) l(e);
  };
  const tx = (p: RnIapPurchase): StoreTransaction => ({ productId: p.productId, proof: p.purchaseToken ?? '', needsFinish: apple, handle: p });

  function listen(): void {
    if (subs.length > 0) return;
    subs = [
      iap.purchaseUpdatedListener((p) => {
        // 문서(v14.7): 복원된 구매도 purchased로 온다. 복원인지는 키트가 restore 중인지로 안다
        emit({ ...tx(p), status: p.purchaseState === 'pending' ? 'pending' : 'purchased' });
      }),
      iap.purchaseErrorListener((err) => {
        const cancelled = (err.code !== undefined && err.code === iap.ErrorCode?.UserCancelled) || (err.code !== undefined && cancelCodes.has(err.code));
        emit({ status: cancelled ? 'canceled' : 'error', productId: err.productId ?? '', proof: '', needsFinish: false });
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
          const period = normalizeUnit(p.subscriptionInfoIOS?.subscriptionPeriod?.unit);
          out.push({
            productId,
            kind,
            price: p.displayPrice ?? '',
            ...(apple && kind === 'subscription' && period ? { apple: { subscriptionPeriod: { unit: period, value: p.subscriptionInfoIOS?.subscriptionPeriod?.value ?? 0 } } } : {}),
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
      const account =
        accountField === 'both'
          ? { obfuscatedAccountId: req.accountToken, obfuscatedAccountIdAndroid: req.accountToken }
          : { [accountField]: req.accountToken };
      const request: Record<string, unknown> = apple
        ? {
            // 문서: appAccountToken은 UUID 형식이어야 하고, 아니면 애플이 null로 돌려준다. andDangerouslyFinishTransactionAutomatically를 끄고 키트가 직접 끝낸다
            apple: { sku, appAccountToken: req.accountToken, andDangerouslyFinishTransactionAutomatically: false },
          }
        : {
            google: {
              skus: [sku],
              ...account,
              // 구독이면 고른 요금제의 제안 토큰. 실기기에서 확인 필요: 'google' 안에 두는 위치(문서가 위치를 버전마다 달리 보여 준다)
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
      else await iap.deepLinkToSubscriptions?.({ skuAndroid: productId });
    },
  };
}
