// 스토어 밖 결제(웹 결제창)의 앱 쪽. 서버 POST /iap/web/checkout · /iap/web/confirm과 짝이다(spec.md 16장).
//
// 키트는 브라우저를 열지 않는다. 흐름:
//   1. checkout: 서버에 주문을 연다. 결제창 주소(url, Stripe · PayPal)나 결제창 SDK에 넣을 값(params, 토스 · PortOne · 나이스)을 받는다
//   2. 앱이 결제창을 연다(외부 브라우저, 인앱 브라우저, 앱이 둔 결제 페이지). 결제창은 앱의 돌아올 주소(딥 링크)로 돌아온다
//   3. handleReturn: 돌아온 주소에서 주문 번호 · 결제 키 · 금액을 읽어 서버에 확인을 낸다. 권한은 응답으로 바로 반영된다
//   4. resume: 앱을 켜거나 앞으로 올 때 부른다. 결제 키를 받았는데 확인을 끝내지 못한 주문을 다시 낸다(같은 주문은 서버가 한 번만 지급한다)
//
// 결제 키를 받기 전에 앱이 꺼진 주문은 다시 내지 않는다. 승인을 우리가 부르는 공급자(토스 · 나이스)는 승인 없이 돈이 나가지 않고,
// 결제창 안에서 끝나는 공급자(Stripe · PortOne)는 서버의 대조 · 웹훅이 닫는다.
library;

import 'dart:convert';

import 'entitlements.dart';
import 'kit.dart';

/// 웹 결제 확인의 결과
enum IapWebStatus {
  /// 지급했다(권한 반영됨)
  granted,

  /// 전에 이미 지급한 주문이다(권한 반영됨)
  already,

  /// 공급자에서 결과를 아직 모른다. 서버가 이어서 확인하고, resume이 다시 묻는다
  pending,

  /// 가상 계좌 입금을 기다린다(depositDue까지)
  waitingDeposit,

  /// 결제가 이뤄지지 않았다(사용자가 취소, 공급자가 거절, 결제창 기한이 지남)
  failed,

  /// 서버가 받지 않았다(금액이 다름, 이미 가진 권한, 판매 중지 등). message를 보인다
  rejected,

  /// 서버에 닿지 못했다. 저장해 두고 resume이 다시 낸다
  retryLater,
}

class IapWebResult {
  const IapWebResult(this.status, {this.orderId = '', this.message = '', this.code = '', this.depositDue});
  final IapWebStatus status;
  final String orderId, message, code;
  final DateTime? depositDue;

  bool get paid => status == IapWebStatus.granted || status == IapWebStatus.already;
}

/// 서버가 연 주문. 앱은 url이 있으면 그 주소를 열고, 없으면 params를 결제창 SDK(앱이 둔 결제 페이지)에 넘긴다
class IapWebCheckout {
  const IapWebCheckout({required this.route, required this.orderId, required this.amount, required this.currency,
      this.orderName = '', this.expiresAt, this.url, this.providerKey = '', this.params = const {}});
  final String route, orderId, currency, orderName, providerKey;

  /// 최소 단위 정수(KRW는 원, USD는 센트)
  final int amount;
  final DateTime? expiresAt;
  final Uri? url;

  /// 결제창 SDK에 넣을 값(토스 method, PortOne storeId · channelKey · paymentId, 나이스 clientId …). 서버가 정한다
  final Map<String, String> params;

  static IapWebCheckout from(String route, Map<String, dynamic> j) {
    final c = j['checkout'] is Map ? (j['checkout'] as Map).cast<String, dynamic>() : const <String, dynamic>{};
    final url = c['url'] is String && (c['url'] as String).isNotEmpty ? Uri.tryParse(c['url'] as String) : null;
    return IapWebCheckout(
      route: route,
      orderId: '${j['orderId']}',
      amount: (j['amount'] as num?)?.toInt() ?? 0,
      currency: '${j['currency'] ?? ''}',
      orderName: '${j['orderName'] ?? ''}',
      expiresAt: DateTime.tryParse('${j['expiresAt'] ?? ''}'),
      url: url,
      providerKey: '${c['providerKey'] ?? ''}',
      params: {
        if (c['params'] is Map)
          for (final e in (c['params'] as Map).entries) '${e.key}': '${e.value}',
      },
    );
  }
}

/// 돌아온 주소에서 읽은 값
class IapWebReturn {
  const IapWebReturn({required this.orderId, this.providerKey = '', this.amount, this.params = const {}, this.failed = false, this.code = ''});
  final String orderId, providerKey, code;
  final String? amount;
  final Map<String, String> params;

  /// 결제창이 실패 · 취소로 돌아왔다(토스 failUrl의 code, 앱이 붙인 cancel=1 등)
  final bool failed;
}

// 주소에서 읽는 이름. 공급자마다 다르다: 토스 paymentKey · orderId · amount, Stripe {CHECKOUT_SESSION_ID}를 붙인 session_id,
// PayPal token(주문 ID) · PayerID, 나이스 tid, PortOne paymentId(= 주문 번호). 앱이 돌아올 주소를 만들 때 o=, key=를 붙여도 된다
const _orderNames = ['orderId', 'order_id', 'o', 'paymentId'];
const _keyNames = ['providerKey', 'key', 'paymentKey', 'session_id', 's', 'token', 'tid'];

/// 결제창이 돌아온 주소를 읽는다. 주문 번호가 없으면 null(이 키트의 주소가 아니다)
IapWebReturn? iapParseWebReturn(Uri uri) {
  final q = uri.queryParameters;
  String pick(List<String> names) {
    for (final n in names) {
      final v = q[n];
      if (v != null && v.isNotEmpty) return v;
    }
    return '';
  }

  final order = pick(_orderNames);
  if (order.isEmpty) return null;
  var key = pick(_keyNames);
  if (key == order) key = ''; // PortOne은 결제 번호가 주문 번호다(서버가 안다)
  final code = q['code'] ?? '';
  final failed = (code.isNotEmpty && key.isEmpty) || q['cancel'] == '1' || q['status'] == 'cancel' || q['status'] == 'fail';
  final params = <String, String>{
    for (final e in q.entries)
      if (!_orderNames.contains(e.key) && !_keyNames.contains(e.key) && e.key != 'amount' && e.key != 'route') e.key: e.value,
  };
  return IapWebReturn(orderId: order, providerKey: key, amount: q['amount'], params: params, failed: failed, code: code);
}

class IapWebPay {
  IapWebPay._();
  static final instance = IapWebPay._();

  static const _openKey = 'iapkit.web.open';

  /// 결제 키를 받은 뒤 확인을 끝내지 못한 주문을 이만큼 지나도록 다시 낸다(그 뒤에는 서버 대조에 맡긴다)
  static const keep = Duration(days: 2);

  /// 서버에 주문을 연다. 실패하면 IapApiError(판매 중지 409 iap_sales_paused, 상한 409 iap_cap_full,
  /// 이미 가진 권한 409 iap_already_entitled, 웹 가격 없음 422 iap_unknown_product)를 던진다.
  /// 오류 문구는 iapWebErrorText로 보인다
  /// 구독 상품은 공급자가 갱신하는 곳(Stripe)만 연다. 요금제가 여럿이면 planId로 고른다
  /// 애플 외부 구매 안내로 연 결제면 sendAppleExternalToken이 준 externalPurchaseId를 넘긴다(서버가 애플에 보고)
  /// 구글 대체 결제 · 외부 혜택이면 Play Billing Library가 준 externalTransactionToken을 googleExternalToken으로 넘긴다(서버가 구글에 보고)
  Future<IapWebCheckout> checkout(
      {required String route,
      required String productId,
      String? target,
      String? method,
      String? currency,
      String? planId,
      String? externalPurchaseId,
      String? googleExternalToken}) async {
    final t = target ?? IapKit.defaultTarget();
    final res = await IapKit.call('POST', '/iap/web/checkout', {
      'route': route,
      'productId': productId,
      if (t.isNotEmpty) 'target': t,
      if (method != null && method.isNotEmpty) 'method': method,
      if (currency != null && currency.isNotEmpty) 'currency': currency,
      if (planId != null && planId.isNotEmpty) 'planId': planId,
      if (externalPurchaseId != null && externalPurchaseId.isNotEmpty) 'externalPurchaseId': externalPurchaseId,
      if (googleExternalToken != null && googleExternalToken.isNotEmpty) 'googleExternalToken': googleExternalToken,
    });
    if (res is! Map) throw const IapApiError(500, 'iap_bad_reply', '');
    final c = IapWebCheckout.from(route, res.cast<String, dynamic>());
    if (c.providerKey.isNotEmpty) {
      // 결제창 안에서 끝나는 공급자: 앱이 꺼져 돌아오지 못해도 resume이 확인한다
      await _remember(route, c.orderId, c.providerKey, null, const {});
    }
    return c;
  }

  /// 애플 외부 구매 토큰(StoreKit ExternalPurchase · ExternalPurchaseCustomLink가 준 문자열)을 서버에 등록하고
  /// externalPurchaseId를 돌려준다. 토큰은 네이티브 코드에서 받아 넘긴다. 결제를 하지 않았어도 보낸다(서버가 거래 없음을 보고)
  /// 다른 계정의 토큰이면 409 iap_external_token_taken, 서버에서 꺼져 있으면 404
  Future<String> sendAppleExternalToken(String token) async {
    final res = await IapKit.call('POST', '/iap/web/apple/tokens', {'token': token});
    if (res is! Map) throw const IapApiError(500, 'iap_bad_reply', '');
    return '${res['externalPurchaseId'] ?? ''}';
  }

  /// 결제창이 돌아온 주소를 처리한다. 이 키트의 주소가 아니면 null
  Future<IapWebResult?> handleReturn(Uri uri, {String? route}) async {
    final r = iapParseWebReturn(uri);
    if (r == null) return null;
    final saved = await _saved();
    final rt = route ?? uri.queryParameters['route'] ?? saved[r.orderId]?['route'] as String?;
    if (rt == null || rt.isEmpty) return null;
    if (r.failed) {
      await _forget(r.orderId);
      return IapWebResult(IapWebStatus.failed, orderId: r.orderId, code: r.code, message: IapKit.text('not_paid'));
    }
    final key = r.providerKey.isNotEmpty ? r.providerKey : '${saved[r.orderId]?['key'] ?? ''}';
    if (key.isNotEmpty) await _remember(rt, r.orderId, key, r.amount, r.params);
    return confirm(route: rt, orderId: r.orderId, providerKey: key, amount: r.amount, params: r.params);
  }

  /// 서버에 확인을 낸다. 같은 주문을 여러 번 내도 한 번만 지급된다
  Future<IapWebResult> confirm({required String route, required String orderId, String providerKey = '', String? amount, Map<String, String> params = const {}}) async {
    try {
      final res = await IapKit.call('POST', '/iap/web/confirm', {
        'route': route,
        'orderId': orderId,
        if (providerKey.isNotEmpty) 'providerKey': providerKey,
        if (amount != null && amount.isNotEmpty) 'amount': amount,
        if (params.isNotEmpty) 'params': params,
      });
      final j = res is Map ? res.cast<String, dynamic>() : const <String, dynamic>{};
      switch (j['status']) {
        case 'granted':
        case 'already':
          EntitlementStore.instance.apply(j);
          await _forget(orderId);
          return IapWebResult(j['status'] == 'granted' ? IapWebStatus.granted : IapWebStatus.already, orderId: orderId);
        case 'waiting_deposit':
          return IapWebResult(IapWebStatus.waitingDeposit, orderId: orderId, depositDue: DateTime.tryParse('${j['depositDue'] ?? ''}'),
              message: IapKit.text('waiting_deposit'));
      }
      return IapWebResult(IapWebStatus.pending, orderId: orderId, message: IapKit.text('checking'));
    } on IapSignedOut {
      return IapWebResult(IapWebStatus.retryLater, orderId: orderId, message: IapKit.text('submit_failed'));
    } on IapApiError catch (e) {
      final s = iapWebStatusOf(e);
      if (s != IapWebStatus.retryLater) await _forget(orderId);
      return IapWebResult(s, orderId: orderId, code: e.code, message: iapWebErrorText(e));
    } catch (_) {
      return IapWebResult(IapWebStatus.retryLater, orderId: orderId, message: IapKit.text('submit_failed'));
    }
  }

  /// 확인을 끝내지 못한 주문을 다시 낸다. 앱을 켤 때, 앞으로 올 때 부른다. 지급된 것이 있으면 그 결과들을 준다
  Future<List<IapWebResult>> resume() async {
    final saved = await _saved();
    final out = <IapWebResult>[];
    final now = DateTime.now();
    for (final e in saved.entries) {
      final at = DateTime.tryParse('${e.value['at'] ?? ''}');
      if (at == null || now.difference(at) > keep) {
        await _forget(e.key);
        continue;
      }
      final params = <String, String>{
        if (e.value['params'] is Map)
          for (final p in (e.value['params'] as Map).entries) '${p.key}': '${p.value}',
      };
      final r = await confirm(route: '${e.value['route']}', orderId: e.key, providerKey: '${e.value['key'] ?? ''}',
          amount: e.value['amount'] as String?, params: params);
      if (r.status != IapWebStatus.pending && r.status != IapWebStatus.retryLater && r.status != IapWebStatus.waitingDeposit) out.add(r);
    }
    return out;
  }

  /// 확인을 기다리는 주문 수(화면에 "결제 확인 중"을 보일 때)
  Future<int> openCount() async => (await _saved()).length;

  /// 로그아웃 · 계정 전환 때 비운다
  Future<void> clear() => IapKit.storage.remove(_openKey).catchError((_) {});

  Future<Map<String, Map<String, dynamic>>> _saved() async {
    try {
      final raw = await IapKit.storage.get(_openKey);
      if (raw == null) return {};
      return {for (final e in (jsonDecode(raw) as Map).entries) '${e.key}': (e.value as Map).cast<String, dynamic>()};
    } catch (_) {
      return {};
    }
  }

  Future<void> _remember(String route, String orderId, String key, String? amount, Map<String, String> params) async {
    final m = await _saved();
    m[orderId] = {
      'route': route,
      'key': key,
      'amount': ?amount,
      if (params.isNotEmpty) 'params': params,
      'at': (m[orderId]?['at'] as String?) ?? DateTime.now().toIso8601String(),
    };
    await IapKit.storage.set(_openKey, jsonEncode(m)).catchError((_) {});
  }

  Future<void> _forget(String orderId) async {
    final m = await _saved();
    if (m.remove(orderId) == null) return;
    await IapKit.storage.set(_openKey, jsonEncode(m)).catchError((_) {});
  }
}

/// 서버 오류를 결과로 나눈다
IapWebStatus iapWebStatusOf(IapApiError e) {
  switch (e.code) {
    case 'iap_payment_failed':
    case 'iap_order_closed':
      return IapWebStatus.failed;
    case 'iap_payment_in_progress':
    case 'iap_provider_unavailable':
    case 'iap_too_many':
      return IapWebStatus.retryLater;
  }
  if (e.status >= 500 || e.status == 429) return IapWebStatus.retryLater;
  return IapWebStatus.rejected;
}

/// 웹 결제 오류의 보일 문구. 서버가 문구를 주는 오류(상한, 판매 중지)는 서버 문구를 쓴다
String iapWebErrorText(IapApiError e) {
  switch (e.code) {
    case 'iap_already_entitled':
      return IapKit.text('already_entitled');
    case 'iap_amount_mismatch':
      return IapKit.text('amount_mismatch');
    case 'iap_payment_failed':
    case 'iap_order_closed':
      return IapKit.text('not_paid');
    case 'iap_sales_paused':
      return e.message.isNotEmpty ? e.message : IapKit.text('sales_paused');
  }
  if (iapWebStatusOf(e) == IapWebStatus.retryLater) return IapKit.text('submit_failed');
  return e.message.isNotEmpty ? e.message : IapKit.text('start_failed');
}
