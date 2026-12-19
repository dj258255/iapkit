// 정기 결제(빌링키)의 앱 쪽. 서버 /iap/web/billing/*과 짝이다(spec.md 16.6).
//
// 흐름:
//   1. start: 약관을 보인 뒤 부른다. 서버가 카드 등록 창(토스 requestBillingAuth)에 넣을 값(params)을 준다.
//      약관 판(termsVersion)은 기기에 잠시 적어 둔다(돌아오면 confirm에 같이 낸다)
//   2. 앱이 카드 등록 창을 연다. 창은 앱의 돌아올 주소로 customerKey · authKey(실패면 code)를 붙여 돌아온다
//   3. handleReturn: 돌아온 주소로 카드를 등록하고 첫 회차를 결제한다. 결과는 웹 결제와 같은 IapWebResult다
//
// 이미 등록한 카드로 다시 구독하면 창 없이 subscribeWithCard를 부른다.
// 웹 구독은 애플 · 구글 구독 관리 화면에 보이지 않는다. 해지 · 카드 삭제 화면을 앱이 둔다(list · cancel · resume · deleteCard)
library;

import 'dart:convert';

import 'entitlements.dart';
import 'kit.dart';
import 'web_pay.dart';

/// 카드 등록 창에 넣을 값과 결제될 금액
class IapWebBillingStart {
  const IapWebBillingStart({
    required this.route,
    required this.customerRef,
    required this.params,
    required this.productId,
    this.planId = '',
    this.period = '',
    this.amount = 0,
    this.currency = '',
  });
  final String route, customerRef, productId, planId;

  /// `month` · `year`
  final String period;

  /// 최소 단위 정수(원, 센트)
  final int amount;
  final String currency;

  /// 공급자 SDK에 넣을 값(토스: customerKey, method)
  final Map<String, String> params;
}

/// 등록한 카드. 카드 번호는 끝 4자리만 안다
class IapWebCard {
  const IapWebCard({required this.id, required this.route, this.last4 = '', this.issuer = '', this.inUse = false, this.createdAt});
  final int id;
  final String route, last4, issuer;

  /// 자동 갱신 중인 구독이 쓰는 카드(지울 수 없다)
  final bool inUse;
  final DateTime? createdAt;
}

/// 웹 구독 한 건
class IapWebSubscription {
  const IapWebSubscription({
    required this.route,
    required this.originalId,
    required this.productId,
    required this.state,
    this.expiresAt,
    this.graceUntil,
    this.autoRenew = false,
    this.nextChargeAt,
    this.cardId,
    this.renewedBy = 'kit',
  });
  final String route, originalId, productId;

  /// `paid` · `inactive` · `revoked`
  final String state;
  final DateTime? expiresAt, graceUntil, nextChargeAt;
  final bool autoRenew;
  final int? cardId;

  /// `kit`(카드 정기 결제, 키트가 청구) · `provider`(Stripe Billing처럼 공급자가 청구. 카드 관리는 공급자 화면)
  final String renewedBy;

  /// 결제가 실패해 유예 중이다(카드를 바꾸라고 안내한다)
  bool get inGrace => graceUntil != null;
}

class IapWebBilling {
  IapWebBilling._();
  static final instance = IapWebBilling._();

  static const _pendingKey = 'iapkit.web.billing';

  /// 카드 등록 창을 열 값을 받는다. termsVersion은 방금 보인 약관의 판이다(서버가 증적에 남긴다)
  Future<IapWebBillingStart> start({required String route, required String productId, String? planId, required String termsVersion}) async {
    final res = await IapKit.call('POST', '/iap/web/billing/start', {
      'route': route,
      'productId': productId,
      if (planId != null && planId.isNotEmpty) 'planId': planId,
    });
    final j = res is Map ? res.cast<String, dynamic>() : const <String, dynamic>{};
    final s = IapWebBillingStart(
      route: route,
      customerRef: '${j['customerRef'] ?? ''}',
      params: _strings(j['params']),
      productId: '${j['productId'] ?? productId}',
      planId: '${j['planId'] ?? ''}',
      period: '${j['period'] ?? ''}',
      amount: (j['amount'] as num?)?.toInt() ?? 0,
      currency: '${j['currency'] ?? ''}',
    );
    await IapKit.storage
        .set(_pendingKey, jsonEncode({'route': route, 'productId': s.productId, 'planId': s.planId, 'terms': termsVersion, 'ref': s.customerRef}))
        .catchError((_) {});
    return s;
  }

  /// 카드 등록 창에서 돌아온 주소를 처리한다. 이 키트가 연 등록이 아니면 null
  Future<IapWebResult?> handleReturn(Uri uri) async {
    final q = uri.queryParameters;
    final ref = q['customerKey'] ?? '';
    final auth = q['authKey'] ?? '';
    final code = q['code'] ?? '';
    if (ref.isEmpty && code.isEmpty) return null;
    final p = await _pending();
    if (p == null || (ref.isNotEmpty && ref != p['ref'])) return null;
    if (auth.isEmpty) {
      await _clear();
      return IapWebResult(IapWebStatus.failed, code: code, message: IapKit.text('not_paid'));
    }
    final r = await _confirm({
      'route': p['route'],
      'productId': p['productId'],
      if ('${p['planId'] ?? ''}'.isNotEmpty) 'planId': p['planId'],
      'customerRef': ref,
      'params': {'authKey': auth, 'customerKey': ref},
      'termsVersion': p['terms'],
    });
    // 결과를 모르면(통신 실패) 다시 내도 된다: 서버가 이미 열었으면 iap_already_entitled로 막는다. 다만 authKey는 한 번만 쓰여 새 카드 등록이 필요할 수 있다
    if (r.status != IapWebStatus.retryLater) await _clear();
    return r;
  }

  /// 등록한 카드로 구독한다(창 없음)
  Future<IapWebResult> subscribeWithCard({
    required String route,
    required String productId,
    String? planId,
    required int cardId,
    required String termsVersion,
  }) {
    return _confirm({
      'route': route,
      'productId': productId,
      if (planId != null && planId.isNotEmpty) 'planId': planId,
      'billingKeyId': cardId,
      'termsVersion': termsVersion,
    });
  }

  /// 등록한 카드와 웹 구독
  Future<({List<IapWebCard> cards, List<IapWebSubscription> subscriptions})> list() async {
    final res = await IapKit.call('GET', '/iap/web/billing');
    final j = res is Map ? res.cast<String, dynamic>() : const <String, dynamic>{};
    final cards = <IapWebCard>[
      for (final c in (j['cards'] as List? ?? const []).whereType<Map>())
        IapWebCard(
          id: (c['id'] as num).toInt(),
          route: '${c['route'] ?? ''}',
          last4: '${c['cardLast4'] ?? ''}',
          issuer: '${c['cardIssuer'] ?? ''}',
          inUse: c['inUse'] == true,
          createdAt: _time(c['createdAt']),
        ),
    ];
    final subs = <IapWebSubscription>[
      for (final s in (j['subscriptions'] as List? ?? const []).whereType<Map>())
        IapWebSubscription(
          route: '${s['route'] ?? ''}',
          originalId: '${s['originalId'] ?? ''}',
          productId: '${s['productId'] ?? ''}',
          state: '${s['state'] ?? ''}',
          expiresAt: _time(s['expiresAt']),
          graceUntil: _time(s['graceUntil']),
          autoRenew: s['autoRenew'] == true,
          nextChargeAt: _time(s['nextChargeAt']),
          cardId: (s['cardId'] as num?)?.toInt(),
          renewedBy: s['renewedBy'] as String? ?? 'kit',
        ),
    ];
    return (cards: cards, subscriptions: subs);
  }

  /// 해지(자동 갱신 끄기). 만료일까지 이용한다. 만료 시각을 준다
  Future<DateTime?> cancel(String originalId) => _autoRenew('cancel', originalId);

  /// 해지 취소(만료 전에만)
  Future<DateTime?> resume(String originalId) => _autoRenew('resume', originalId);

  /// 카드를 지운다. 자동 갱신 중인 구독이 쓰면 IapApiError(409, iap_billing_in_use)
  Future<void> deleteCard(int id) => IapKit.call('DELETE', '/iap/web/billing/cards/$id');

  /// 앱이 보인 동의 · 고지를 남긴다(kind: terms · recurring_notice · cancel · withdrawal)
  Future<void> consent({required String kind, required String version, String? ref}) =>
      IapKit.call('POST', '/iap/web/consents', {'kind': kind, 'version': version, 'ref': ?ref});

  Future<DateTime?> _autoRenew(String what, String originalId) async {
    final res = await IapKit.call('POST', '/iap/web/billing/$what', {'originalId': originalId});
    return res is Map ? _time(res['expiresAt']) : null;
  }

  Future<IapWebResult> _confirm(Map<String, Object?> body) async {
    try {
      final res = await IapKit.call('POST', '/iap/web/billing/confirm', body);
      final j = res is Map ? res.cast<String, dynamic>() : const <String, dynamic>{};
      final order = '${j['orderId'] ?? ''}';
      if (j['status'] == 'granted' || j['status'] == 'already') {
        EntitlementStore.instance.apply(j);
        return IapWebResult(IapWebStatus.granted, orderId: order);
      }
      // 202: 첫 회차의 결과를 아직 모른다. 서버 대조가 닫고, 권한은 다음 /iap/me에 반영된다
      return IapWebResult(IapWebStatus.pending, orderId: order, message: IapKit.text('checking'));
    } on IapSignedOut {
      return IapWebResult(IapWebStatus.retryLater, message: IapKit.text('submit_failed'));
    } on IapApiError catch (e) {
      return IapWebResult(iapWebStatusOf(e), code: e.code, message: iapWebErrorText(e));
    } catch (_) {
      return IapWebResult(IapWebStatus.retryLater, message: IapKit.text('submit_failed'));
    }
  }

  Future<Map<String, dynamic>?> _pending() async {
    try {
      final raw = await IapKit.storage.get(_pendingKey);
      if (raw == null || raw.isEmpty) return null;
      final m = jsonDecode(raw);
      return m is Map ? m.cast<String, dynamic>() : null;
    } catch (_) {
      return null;
    }
  }

  Future<void> _clear() => IapKit.storage.remove(_pendingKey).catchError((_) {});
}

Map<String, String> _strings(Object? v) => v is Map ? {for (final e in v.entries) '${e.key}': '${e.value}'} : const <String, String>{};

DateTime? _time(Object? v) => v is String && v.isNotEmpty ? DateTime.tryParse(v) : null;
