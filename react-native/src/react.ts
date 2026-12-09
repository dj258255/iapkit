// React에서 쓰는 얇은 훅. 핵심 로직은 index.ts 쪽에 있고, 여기는 상태를 읽어 다시 그리게만 한다.
// react-native를 가져오지 않는다(앱 상태 같은 것은 앱이 넘긴다).
import { createContext, createElement, useContext, useEffect, useSyncExternalStore, type ReactElement, type ReactNode } from 'react';
import type { EntitlementSnapshot } from './entitlements';
import type { Iap } from './index';
import type { IapServiceSnapshot } from './service';

const IapContext = createContext<Iap | null>(null);

export interface IapProviderProps {
  iap: Iap;
  /** true면 마운트될 때 service.start()를 부른다(로그인한 뒤 화면에 둔다). 기본 true */
  autoStart?: boolean;
  /** 앱이 앞으로 올 때 알려 주는 함수. React Native는 AppState.addEventListener('change', s => s === 'active' && cb()) 모양으로 넘긴다 */
  subscribeForeground?: (onForeground: () => void) => () => void;
  children?: ReactNode;
}

export function IapProvider({ iap, autoStart = true, subscribeForeground, children }: IapProviderProps): ReactElement {
  useEffect(() => {
    if (autoStart) void iap.service.start();
  }, [iap, autoStart]);
  useEffect(() => {
    if (!subscribeForeground) return undefined;
    return subscribeForeground(() => iap.service.onForeground());
  }, [iap, subscribeForeground]);
  return createElement(IapContext.Provider, { value: iap }, children);
}

export function useIapInstance(): Iap {
  const iap = useContext(IapContext);
  if (!iap) throw new Error('IapProvider 안에서 써야 해요');
  return iap;
}

export type UseIap = IapServiceSnapshot & {
  buy: Iap['service']['buy'];
  restorePurchases: Iap['service']['restorePurchases'];
  refresh: Iap['service']['refresh'];
  clearResult: Iap['service']['clearResult'];
};

/** 결제 서비스의 상태(busy, loading, plans, details, lastResult, lastMessage)와 동작 */
export function useIap(): UseIap {
  const { service } = useIapInstance();
  const snap = useSyncExternalStore(service.subscribe, service.getSnapshot, service.getSnapshot);
  return {
    ...snap,
    buy: service.buy.bind(service),
    restorePurchases: service.restorePurchases.bind(service),
    refresh: service.refresh.bind(service),
    clearResult: service.clearResult.bind(service),
  };
}

/** 권한 사본: has('pro'), unitsFor(target), subscription, products, seller, unreadNotices */
export function useEntitlements(): EntitlementSnapshot {
  const { entitlements } = useIapInstance();
  return useSyncExternalStore(entitlements.subscribe, entitlements.getSnapshot, entitlements.getSnapshot);
}
