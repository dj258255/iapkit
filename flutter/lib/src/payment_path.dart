// 지역별 결제 안내 훅(spec.md 16.22). 앱 안 결제와 스토어 밖 결제(웹 결제, 애플 외부 구매, 구글 대체 결제) 중
// 어느 것을 보일지는 앱이 정한다. 키트는 판단에 쓸 값(플랫폼, 스토어 나라, 웹으로 파는 금액)을 모아 앱의 함수에 넘기고,
// 고를 수 없는 답(웹으로 팔지 않는 상품, 플랫폼이 맞지 않는 외부 결제)은 앱 안 결제로 돌린다. 화면은 앱이 만든다.
library;

import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:in_app_purchase/in_app_purchase.dart';

import 'entitlements.dart';
import 'kit.dart';

/// 스토어 밖 결제로 파는 상품과 금액(서버 /iap/me의 web 한 줄)
class IapWebOffer {
  const IapWebOffer({required this.route, required this.productId, required this.currency, required this.amount});
  final String route, productId, currency;

  /// 통화의 최소 단위 정수(KRW 4900, USD 999 = 9.99)
  final int amount;

  static IapWebOffer? from(Object? j) {
    if (j is! Map) return null;
    final route = '${j['route'] ?? ''}', product = '${j['productId'] ?? ''}';
    final amount = j['amount'];
    if (route.isEmpty || product.isEmpty || amount is! num) return null;
    return IapWebOffer(route: route, productId: product, currency: '${j['currency'] ?? ''}', amount: amount.toInt());
  }
}

/// 결제 경로
enum IapPaymentPath {
  /// 앱 안 결제(App Store · Google Play)
  store,

  /// 웹 결제(PG). 앱 밖에서 사서 앱에서 쓴다
  web,

  /// 애플 외부 구매 권한으로 안내하는 웹 결제(iOS). StoreKit 외부 구매 시트 → sendAppleExternalToken → checkout(externalPurchaseId)
  appleExternal,

  /// 구글 대체 결제 · 외부 혜택으로 안내하는 웹 결제(Android). Play Billing Library 토큰 → checkout(googleExternalToken)
  googleExternal,
}

/// 앱이 고른 결제 경로. 스토어 밖 경로면 어느 PG(route)로 팔지도 고른다
class IapPaymentChoice {
  const IapPaymentChoice._(this.path, this.route, [this.offer]);
  const IapPaymentChoice.store() : this._(IapPaymentPath.store, '');
  const IapPaymentChoice.web(String route) : this._(IapPaymentPath.web, route);
  const IapPaymentChoice.appleExternal(String route) : this._(IapPaymentPath.appleExternal, route);
  const IapPaymentChoice.googleExternal(String route) : this._(IapPaymentPath.googleExternal, route);

  final IapPaymentPath path;
  final String route;

  /// 스토어 밖 경로면 그 PG의 금액(choose가 채운다)
  final IapWebOffer? offer;

  bool get isStore => path == IapPaymentPath.store;
}

/// 판단에 쓸 값
class IapPaymentContext {
  const IapPaymentContext({required this.productId, required this.platform, required this.storefront, required this.webOffers});
  final String productId;

  /// 'ios', 'android' 또는 'other'
  final String platform;

  /// 스토어 계정의 나라(대문자). iOS는 ISO 3166-1 세 글자(KOR), Android는 두 글자(KR). 모르면 빈 값
  final String storefront;

  /// 이 상품을 웹으로 파는 PG와 금액. 비면 스토어 밖 경로를 고를 수 없다
  final List<IapWebOffer> webOffers;
}

/// 앱의 판단 함수. 사용자의 선택을 미리 정해 두는 데 쓰지 않는다(선택 화면을 보일지, 무엇을 먼저 보일지는 앱과 각 스토어 규칙의 일)
typedef IapPaymentChooser = FutureOr<IapPaymentChoice> Function(IapPaymentContext context);

class IapPayments {
  IapPayments._();
  static final instance = IapPayments._();

  /// 앱의 판단 함수. 없으면 늘 앱 안 결제다
  IapPaymentChooser? chooser;

  /// 스토어 나라를 읽는 함수(시험에서 바꾼다). 결제가 꺼진 빌드는 스토어 플러그인을 만들지 않는다
  Future<String> Function() storefront = () async => IapKit.enabled ? InAppPurchase.instance.countryCode() : '';

  /// 이 상품을 어느 경로로 팔지 앱의 함수에 묻는다. 고를 수 없는 답은 앱 안 결제로 돌린다:
  /// 웹으로 팔지 않는 상품 · PG, iOS가 아닌 기기의 애플 외부 구매, Android가 아닌 기기의 구글 대체 결제
  Future<IapPaymentChoice> choose(String productId) async {
    final c = chooser;
    if (c == null) return const IapPaymentChoice.store();
    final offers = [for (final o in EntitlementStore.instance.webOffers) if (o.productId == productId) o];
    var country = '';
    try {
      country = (await storefront()).trim().toUpperCase();
    } catch (_) {
      // 스토어에 닿지 못하면 나라를 모르는 채로 묻는다
    }
    final platform = switch (defaultTargetPlatform) {
      TargetPlatform.iOS => 'ios',
      TargetPlatform.android => 'android',
      _ => 'other',
    };
    final got = await c(IapPaymentContext(productId: productId, platform: platform, storefront: country, webOffers: offers));
    if (got.isStore) return got;
    if ((got.path == IapPaymentPath.appleExternal && platform != 'ios') || (got.path == IapPaymentPath.googleExternal && platform != 'android')) {
      return const IapPaymentChoice.store();
    }
    for (final o in offers) {
      if (o.route == got.route) return IapPaymentChoice._(got.path, got.route, o);
    }
    return const IapPaymentChoice.store();
  }
}
