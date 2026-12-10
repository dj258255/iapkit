// iapkit-react-native 예제 화면 하나. 서버 주소, 권한, 상품, 구매, 복원, 최근 오류를 보여 준다.
// 실제 결제는 하지 않는다. Play에 등록되지 않은 앱이라 상품 조회는 실패하는 것이 정상이다.
import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  AppState,
  Button,
  Platform,
  SafeAreaView,
  ScrollView,
  StyleSheet,
  Text,
  TextInput,
  View,
} from 'react-native';
import * as RNIap from 'react-native-iap';
import {
  createIap,
  IapApiError,
  type IapProduct,
} from 'iapkit-react-native';
import { createReactNativeIapAdapter } from 'iapkit-react-native/react-native-iap';
import {
  IapProvider,
  useEntitlements,
  useIap,
} from 'iapkit-react-native/react';

// 안드로이드 에뮬레이터에서 호스트 PC는 10.0.2.2. iOS 시뮬레이터는 localhost
const DEFAULT_URL =
  Platform.OS === 'android' ? 'http://10.0.2.2:8080' : 'http://localhost:8080';

// 화면 밖에서 바뀌는 값(서버 주소, 최근 오류)을 api 함수가 읽도록 모듈 변수로 둔다
const settings = { baseUrl: DEFAULT_URL, user: '7' };
let reportError: (msg: string) => void = () => {};

// 기기 저장소: 예제라 메모리에만 둔다(앱을 끄면 사라진다)
const mem = new Map<string, string>();

const iap = createIap({
  enabled: true,
  api: async (method, path, body) => {
    try {
      const res = await fetch(settings.baseUrl + path, {
        method,
        headers: { 'X-User': settings.user, 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (res.status === 202 || res.status === 204) return null;
      const json = await res.json().catch(() => null);
      if (!res.ok) {
        throw new IapApiError(
          res.status,
          json?.error?.code ?? '',
          json?.error?.message ?? '',
        );
      }
      return json;
    } catch (e) {
      reportError(`api ${method} ${path}: ${String(e)}`);
      throw e;
    }
  },
  storage: {
    get: async k => mem.get(k) ?? null,
    set: async (k, v) => void mem.set(k, v),
    remove: async k => void mem.delete(k),
  },
  // 실제 react-native-iap 모듈을 그대로 넘긴다(타입이 맞는지는 tsc가 본다)
  store: () =>
    createReactNativeIapAdapter(RNIap, {
      platform: Platform.OS === 'ios' ? 'ios' : 'android',
    }),
});

const onForeground = (cb: () => void) => {
  const sub = AppState.addEventListener('change', s => s === 'active' && cb());
  return () => sub.remove();
};

function Screen() {
  const ent = useEntitlements();
  const { plans, busy, loading, lastResult, lastMessage, buy, restorePurchases, refresh, details } =
    useIap();
  const [url, setUrl] = useState(DEFAULT_URL);
  const [lastError, setLastError] = useState<string>('(없음)');
  const [storeState, setStoreState] = useState('(확인 전)');
  const once = useRef(false);

  useEffect(() => {
    reportError = m => setLastError(m);
    if (once.current) return;
    once.current = true;
    // 스토어 연결 시도. 연결 못 해도 앱이 죽지 않고 오류 문구로 떨어지는지 본다
    (async () => {
      try {
        const ok = await iap.kit.createStore().isAvailable();
        setStoreState(ok ? '연결됨' : '연결 안 됨(false)');
      } catch (e) {
        setStoreState('오류');
        setLastError(`store: ${String(e)}`);
      }
    })();
  }, []);

  const products = ent.products;
  const detailIds = useMemo(() => Object.keys(details), [details]);

  const onUrl = (v: string) => {
    setUrl(v);
    settings.baseUrl = v;
  };
  const guard = (name: string, fn: () => Promise<unknown>) => async () => {
    try {
      await fn();
    } catch (e) {
      setLastError(`${name}: ${String(e)}`);
    }
  };
  const buyProduct = (p: IapProduct) =>
    guard('buy', () => {
      // 구독이면 첫 요금제, 아니면 대상 빈 값으로 한 번 사는 상품
      return p.kind === 'subscription' ? buy(p, { plan: plans[0] }) : buy(p);
    });

  return (
    <SafeAreaView style={s.root}>
      <ScrollView contentContainerStyle={s.body}>
        <Text style={s.h1}>iapkit 예제</Text>

        <Text style={s.h2}>서버 주소</Text>
        <TextInput
          style={s.input}
          value={url}
          onChangeText={onUrl}
          autoCapitalize="none"
          autoCorrect={false}
          testID="server-url"
        />

        <Text style={s.h2}>스토어 연결</Text>
        <Text testID="store-state">{storeState}</Text>

        <Text style={s.h2}>권한</Text>
        <Text testID="entitlements">
          {ent.entitlements.size === 0 ? '(없음)' : [...ent.entitlements].join(', ')}
          {' / 서버 응답 '}
          {ent.loaded ? '받음' : '아직'}
        </Text>

        <Text style={s.h2}>상품</Text>
        <Button
          title={loading ? '불러오는 중...' : '상품 목록 불러오기'}
          onPress={guard('refresh', refresh)}
          disabled={loading}
        />
        {products.length === 0 && <Text>(서버 상품 없음)</Text>}
        {products.map(p => (
          <View key={p.productId} style={s.row}>
            <Text style={s.grow}>
              {p.productId} ({p.kind}){detailIds.includes(p.productId) ? ' - 스토어 정보 있음' : ''}
            </Text>
            <Button title="구매" onPress={buyProduct(p)} disabled={busy} />
          </View>
        ))}

        <View style={s.gap} />
        <Button title="구매 복원" onPress={guard('restore', restorePurchases)} disabled={busy} />

        <Text style={s.h2}>결과</Text>
        <Text testID="last-result">
          {lastResult ?? '(없음)'} {lastMessage ?? ''}
        </Text>

        <Text style={s.h2}>최근 오류</Text>
        <Text testID="last-error" style={s.err}>
          {lastError}
        </Text>
      </ScrollView>
    </SafeAreaView>
  );
}

export default function App() {
  return (
    <IapProvider iap={iap} subscribeForeground={onForeground}>
      <Screen />
    </IapProvider>
  );
}

const s = StyleSheet.create({
  root: { flex: 1, backgroundColor: '#fff' },
  body: { padding: 16 },
  h1: { fontSize: 22, fontWeight: '700', marginBottom: 8 },
  h2: { fontSize: 15, fontWeight: '600', marginTop: 14, marginBottom: 4 },
  input: { borderWidth: 1, borderColor: '#999', padding: 8, borderRadius: 4 },
  row: { flexDirection: 'row', alignItems: 'center', marginTop: 6 },
  grow: { flex: 1 },
  gap: { height: 12 },
  err: { color: '#b00020' },
});
