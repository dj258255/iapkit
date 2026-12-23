// 인앱결제(스토어 결제 창과 서버 검증 사이를 잇는다). 결정 기록: docs/adr/0002-iap-design.md, 붙이는 법: README.md
//
// 흐름: 서버에서 계정 연결 값을 받는다 → 스토어 결제 → 스토어가 준 구매 증거를 서버에 낸다 → 서버가 지급했다고 답하면 거래를 끝낸다.
// - 지급 근거는 서버가 스토어에 다시 물어 받은 답이다. 앱은 증거를 전달만 한다.
// - 거래를 끝내는 것은 서버 응답 뒤다(D10). 끝내지 않은 거래는 iOS는 앱을 켤 때 스토어가 다시 주고, 안드로이드는 앱이 직접 물어 다시 낸다.
// - 구매 증거: 애플은 스토어가 서명한 거래(StoreKit 2의 JWS), 구글은 구매 토큰. 둘 다 verificationData.serverVerificationData에 있다.
// - 안드로이드의 확인(acknowledge·consume)은 서버가 한다. 앱은 completePurchase를 부르지 않는다(서버가 거절한 구매를 앱이 확인해 버리지 않게).
library;

import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart' show PlatformException;
import 'package:flutter/widgets.dart' show AppLifecycleListener;
import 'package:in_app_purchase/in_app_purchase.dart';
import 'package:in_app_purchase_android/in_app_purchase_android.dart' hide kIAPSource; // 같은 이름이 storekit에도 있다. 여기서는 애플 값을 쓴다
import 'package:in_app_purchase_storekit/in_app_purchase_storekit.dart';
import 'package:in_app_purchase_storekit/store_kit_2_wrappers.dart';

import 'entitlements.dart';
import 'kit.dart';
import 'plan.dart';

enum IapResult { granted, already, inactive, pending, rejected, retryLater }

class IapService extends ChangeNotifier {
  IapService._();
  static final instance = IapService._();

  // 스토어 플러그인은 실제로 쓸 때 처음 만든다(결제가 꺼진 빌드와 시험에서는 만들지 않는다)
  InAppPurchase get _store => InAppPurchase.instance;
  StreamSubscription<List<PurchaseDetails>>? _sub;
  AppLifecycleListener? _life;
  DateTime? _lastResubmit;

  /// 결제창에서 돌아왔는데 스토어 결과가 오지 않을 때 버튼 잠금을 푸는 타이머(_watchBusy)
  Timer? _busyTimer;

  /// 스토어 결제창을 띄웠는지(띄우기 직전부터 결과를 받을 때까지). 서버에 결제 의도를 남기는 중에는 false라 타이머가 잠금을 풀지 않는다
  bool _sheetUp = false;

  /// 계정 세대. reset()마다 오른다. 비동기 일은 시작할 때 값을 잡아 두고, 끝났을 때 값이 다르면(그사이 계정이 바뀌었으면)
  /// 앞 계정의 응답을 지금 계정의 상태에 넣지 않는다
  int _epoch = 0;

  /// 한 번 사는 상품을 사려고 고른 대상. 구매 제출에 같이 보낸다(서버는 결제 의도의 대상을 먼저 본다)
  String? _target;

  /// 결제 의도 번호(POST /iap/intent). 서버가 이 번호로 어느 대상의 구매인지 찾고, 상한이 있으면 몇 분 동안 그 수량을 잡는다.
  /// 결제를 취소하거나 실패하면 바로 지운다. 결제 대기는 지우지 않는다(나중에 끝날 결제가 대상을 찾는다). 제출하면 서버가 지운다
  String? _reservation;

  /// 기기에 남긴 지금 결제(상품, 대상, 의도 번호). 결제 중 앱이 꺼져도 다시 켰을 때 그 거래에 붙여 낸다
  static const _buyingKey = 'iap-buying:v1';

  /// 지금 결제창을 띄운 상품. 예약 번호와 대상은 이 상품의 거래에만 붙인다(전에 끝내지 못한 다른 거래가 가져가지 않게)
  String? _buying;
  bool _restoring = false;

  /// 지금 버튼을 잠근 결제의 상품(구독 포함). 다른 상품의 옛 거래 이벤트가 이 결제의 버튼·결과·의도를 건드리지 않게 본다
  String? _active;

  /// 이번 실행에서 결제 대기로 남은 상품. 대기 중에 같은 상품을 다시 사려다 스토어 창을 닫으면(구글 "Purchase already pending")
  /// 취소 이벤트가 온다. 그때 대기 안내를 지우면 첫 결제가 사라진 것처럼 보여서, 다시 대기 안내를 보인다.
  /// 결제가 끝나거나(구매·복원), 진행 중인 결제가 없을 때 그 상품의 취소·오류가 오면(대기 결제 자체가 끝남) 뺀다
  final Set<String> _pendingProducts = {};

  /// 서버에 내는 중인 거래 수. 복원은 이것이 끝날 때까지 기다린다
  int _submitting = 0;

  /// 안드로이드: 서버가 끝내도 된다고 답하지 않은 구매가 있을 수 있는지(통신 끊김, 서버 오류, 확인 중 등).
  /// 구매 스트림은 같은 구매를 다시 주지 않아서, 앱이 켜진 채로는 앱이 직접 다시 내야 한다. 구글은 3일(시험 구매 3분) 안에 확인되지 않으면 환불한다.
  /// 서버는 앱 제출이나 스토어 알림으로 거래를 알기 때문에, 다시 내지 못하면 알림에만 기대게 된다
  bool _unsent = false;

  /// 다시 내기 백오프 타이머와 지금까지 쓴 횟수. 앱이 켜져 있는 동안만 돈다
  Timer? _retryTimer;
  int _retryCount = 0;

  /// 실패 뒤 다시 내는 간격(합쳐서 약 7분 반). 연결이 돌아온 것을 알려 주는 이벤트가 없어서(새 의존성을 넣지 않는다) 짧게 시작해 두 배씩 늘린다.
  /// 끝없이 두드리지 않고 배터리와 서버를 아낀다. 다 쓰면 앱이 다시 앞으로 올 때(onResume)나 다음 실행 때 이어서 본다
  static const _retryDelays = [Duration(seconds: 15), Duration(seconds: 30), Duration(seconds: 60), Duration(seconds: 120), Duration(seconds: 240)];

  /// 시험에서 플랫폼과 스토어 조회를 바꿔 끼운다
  @visibleForTesting
  bool? androidForTest;
  @visibleForTesting
  Future<List<GooglePlayPurchaseDetails>> Function()? pastPurchasesForTest;
  @visibleForTesting
  List<Duration>? retryDelaysForTest;
  /// 시험에서 iOS의 현재 구매(Transaction.currentEntitlements)의 상품 ID를 바꿔 끼운다
  @visibleForTesting
  Future<List<String>> Function()? currentProductsForTest;
  /// 시험에서 "지금 이 상품을 사는 중"으로 둔다(buy()는 스토어 플러그인을 부른다)
  @visibleForTesting
  set buyingForTest(String? productId) => _buying = productId;
  @visibleForTesting
  set activeForTest(String? productId) => _active = productId;
  bool get _android => androidForTest ?? Platform.isAndroid;

  /// 결제·복원이 진행 중인지(버튼을 잠근다. 연타와 결제 중 계정 전환을 막는다)
  bool busy = false;

  /// 스토어에서 상품과 가격을 받는 중인지(화면이 '살 수 없어요'를 먼저 보이지 않게)
  bool loading = false;

  /// 이번 실행에서 서버 상태를 받았는지(기기에 남긴 지난번 값이 아니라)
  bool synced = false;

  /// 마지막 결과와 사용자에게 보일 말
  IapResult? lastResult;
  String? lastMessage;

  /// 마지막 구독 결제가 다른 앱 계정에 연결된 구독이라 거절됐고, 구매 복원(restorePurchases)으로 이 계정에 옮길 수 있는지.
  /// 앱은 결제 단추 대신 "이 계정으로 옮기기"를 보일 수 있다. 저절로 옮기지 않는다: 먼저 쓰던 계정의 권한이 꺼진다
  bool lastMovable = false;

  /// 스토어가 알려 준 상품(가격 문자열 포함). 키는 상품 ID
  Map<String, ProductDetails> details = const {};

  /// 살 수 있는 구독 요금제(월간 먼저)
  List<IapPlan> plans = const [];

  /// 앱의 주 화면이 뜰 때마다(앱을 켤 때, 로그아웃 뒤 다시 로그인했을 때): 서버에서 지금 계정의 상태를 받는다.
  /// 스토어의 거래를 듣는 일은 앱 실행당 한 번이고, 상태 받기는 계정마다 한다(로그인하면 셸이 새로 만들어져 다시 불린다).
  /// iOS는 끝내지 않은 거래가 구매 스트림으로 다시 온다. 안드로이드는 다시 오지 않아 직접 묻는다(_resubmitAndroid)
  Future<void> start() async {
    if (!IapKit.enabled) return;
    final first = _sub == null;
    if (first) _sub = _store.purchaseStream.listen(_onPurchases, onError: (Object _) {});
    await EntitlementStore.instance.restore();
    await refresh();
    if (Platform.isAndroid) unawaited(_resubmitAndroid());
    if (first) _life = AppLifecycleListener(onResume: _onResume);
  }

  void _onResume() {
    // 결제창에서 돌아왔다: 스토어 결과는 구매 스트림이 준다. 끝내 오지 않으면 버튼이 잠긴 채 남지 않게 지켜본다
    if (busy) {
      _watchBusy();
      return;
    }
    if (!_android) return; // iOS: 끝내지 않은 거래는 스토어가 구매 스트림으로 다시 준다
    // 안드로이드: 다시 앞으로 올 때도 묻는다(결제 대기가 앱 밖에서 끝난 경우 등)
    if (!_unsent) {
      unawaited(_resubmitAndroid());
      return;
    }
    // 내지 못한 구매가 있다: 1분 제한 없이 바로 다시 낸다. 백오프는 처음부터 다시 센다. 이미 내는 중이면 겹치지 않는다
    if (_submitting > 0) return;
    _retryTimer?.cancel();
    _retryTimer = null;
    _retryCount = 0;
    unawaited(_resubmitAndroid(force: true));
  }

  /// [_unsent]를 켜고 백오프 재시도를 건다. 이미 걸려 있으면 그대로 둔다
  void _scheduleRetry() {
    _unsent = true;
    final delays = retryDelaysForTest ?? _retryDelays;
    if (_retryTimer != null || _retryCount >= delays.length) return;
    final epoch = _epoch;
    _retryTimer = Timer(delays[_retryCount++], () {
      _retryTimer = null;
      if (epoch != _epoch || !_unsent) return; // 그사이 로그아웃했거나 이미 다 냈다
      if (_submitting > 0) {
        _scheduleRetry(); // 다른 제출이 도는 중이다. 겹치지 않게 다음 간격에 본다
        return;
      }
      unawaited(_resubmitAndroid(force: true));
    });
  }

  void _clearRetry() {
    _unsent = false;
    _retryCount = 0;
    _retryTimer?.cancel();
    _retryTimer = null;
  }

  /// 결제창이 닫히고 앱이 앞으로 왔는데 [_busyTimeout] 안에 스토어 결과(구매 스트림)가 오지 않으면 버튼 잠금을 푼다.
  /// 결과가 늦게 와도 구매 스트림이 그대로 처리한다(서버 제출, 결과 문구).
  /// 풀지 않는 때: 서버에 내는 중, 복원 중(복원은 스스로 끝낸다), 결제창을 띄우기 전(결제 의도를 남기는 중).
  /// 지금 결제의 대상·의도 번호는 지우지 않는다. 늦게 온 결제 결과가 그 대상으로 들어가야 한다
  void _watchBusy() {
    _busyTimer?.cancel();
    final epoch = _epoch;
    _busyTimer = Timer(_busyTimeout, () async {
      bool stale() => !busy || epoch != _epoch || _submitting > 0 || _restoring || !_sheetUp;
      if (stale()) return;
      // 안드로이드는 결과를 잃었을 수 있으니 구글에 직접 묻는다. 결제가 됐으면 여기서 서버에 낸다
      var message = IapKit.text('no_result');
      if (Platform.isAndroid) {
        final r = await _resubmitAndroid(force: true);
        if (epoch != _epoch || !busy) return;
        if (r.sent > 0) message = IapKit.text(r.left == 0 ? 'unfinished_cleared' : 'unfinished_left');
      }
      if (stale()) return;
      _done(IapResult.retryLater, message);
    });
  }

  /// iOS는 길게 둔다: 소비성 상품은 버튼이 풀리면 두 번째 결제가 그대로 들어간다(안드로이드는 구글이 "이미 가진 상품"으로 막는다).
  /// 은행 인증 앱을 다녀오는 결제가 30초를 넘길 수 있다(리뷰 2026-12-01). 결제를 켜기 전에 끝나지 않은 거래를 확인하고 푸는 방식으로 바꾼다
  static final _busyTimeout = Duration(seconds: Platform.isIOS ? 120 : 30);

  /// 로그아웃·계정 전환 때(local_reset) 앞 계정의 값을 비운다. 특히 synced: 남아 있으면 새 계정의 상태를 받기 전에
  /// 비워진 수량(0)으로 앱이 산 것을 닫는 일(예: 앱이 정한 상한을 맞추는 정리)이 돈다. 스토어 듣기는 그대로 둔다(앱 실행당 한 번)
  void reset() {
    _epoch++;
    _pendingProducts.clear();
    // 앞 계정의 refresh가 아직 돌고 있어도 새 계정의 refresh가 돌 수 있게 푼다. 앞 계정의 응답은 세대가 달라 버린다
    loading = false;
    _refreshAgain = false;
    synced = false;
    details = const {};
    plans = const [];
    busy = false;
    lastResult = null;
    lastMessage = null;
    lastMovable = false;
    _buying = null;
    _active = null;
    _target = null;
    _reservation = null;
    _lastResubmit = null;
    _clearRetry();
    _busyTimer?.cancel();
    _sheetUp = false;
    unawaited(_clearBuying()); // 앞 계정의 결제다
    notifyListeners();
  }

  @override
  void dispose() {
    _life?.dispose();
    _retryTimer?.cancel();
    _busyTimer?.cancel();
    unawaited(_sub?.cancel());
    super.dispose();
  }

  /// 안드로이드: 결제는 됐는데 서버가 아직 확인(소비)하지 못한 구매를 스토어에 물어 다시 낸다.
  /// 구매 스트림은 앱이 떠 있을 때만 와서, 제출이 실패한 채 앱이 꺼지면 다시 오지 않는다. 3일 안에 확인하지 않으면 구글이 환불한다.
  /// 복원(restore)으로 내지 않는다. 다른 계정의 구독을 이 계정으로 옮기지 않게
  /// force는 1분 제한을 건너뛴다(결제가 "이미 가진 상품"으로 실패했을 때).
  /// sent는 서버에 낸 구매 수, left는 그중 서버가 끝내도 된다고 답하지 않은 수(서버 오류, 망 끊김, 다른 계정의 구독 등)
  Future<({int sent, int left})> _resubmitAndroid({bool force = false}) async {
    final now = DateTime.now();
    if (!force && _lastResubmit != null && now.difference(_lastResubmit!) < const Duration(minutes: 1)) return (sent: 0, left: 0);
    _lastResubmit = now;
    final epoch = _epoch;
    var sent = 0, left = 0;
    var queried = false;
    final wasUnsent = _unsent; // 시작할 때 제출 실패가 남아 있었는지(끝에서 상태를 다시 읽을지 정한다)
    _submitting++; // 내는 동안 복원과 잠금 타이머가 기다린다
    try {
      final past = pastPurchasesForTest != null
          ? await pastPurchasesForTest!()
          : (await _store.getPlatformAddition<InAppPurchaseAndroidPlatformAddition>().queryPastPurchases()).pastPurchases;
      queried = true;
      for (final p in past) {
        if (epoch != _epoch) break; // 그사이 로그아웃했다. 앞 계정의 구매를 새 계정으로 내지 않는다
        if (p.status != PurchaseStatus.purchased || p.billingClientPurchase.isAcknowledged) continue;
        final r = await _submit(p, restore: false);
        sent++;
        if (!r.$2) left++;
      }
    } catch (_) {
      // 스토어에 닿지 못했다. 내지 못한 구매가 있었다면 백오프로 다시 본다. 아니면 다음 실행에 본다
      if (_unsent && epoch == _epoch) _scheduleRetry();
    } finally {
      _submitting--;
    }
    // 스토어를 끝까지 보았고 남은 것이 없으면 다 냈다
    if (queried && left == 0 && epoch == _epoch && _submitting == 0) {
      _clearRetry();
      // 제출이 실패했던 구매를 우리가 내지 않고 끝났다면, 서버가 스토어 알림(RTDN)으로 먼저 받아 확인·지급을 끝냈을 수 있다
      // (스토어에서 이미 확인됨으로 보여 건너뛰었거나, 이미 사라졌다). 이때 EntitlementStore는 옛 상태라, 앱을 다시 켜기 전까지 권한이 안 보인다.
      // 낸 것이 있으면(sent > 0) 그 응답을 apply했으니 다시 읽지 않는다. 건너뛴 것만 있는 경우로 좁힌다
      if (wasUnsent && sent == 0) unawaited(_refreshAfterAcked());
    }
    return (sent: sent, left: left);
  }

  /// 이미 도는 refresh가 있으면 그 응답은 서버가 지급을 끝내기 전의 것일 수 있다: 끝난 뒤 한 번 더 읽도록 표시만 하고 돌아온다
  bool _refreshAgain = false;

  Future<void> _refreshAfterAcked() async {
    if (loading) {
      _refreshAgain = true;
      return;
    }
    await refresh();
  }

  /// 서버에서 내 상태와 상품 목록을 받고, 스토어에서 그 상품의 가격을 받는다
  Future<void> refresh() async {
    if (!IapKit.enabled || loading) return;
    loading = true; // 여기서는 알리지 않는다(화면의 initState 안에서 불린다). 끝날 때 알린다
    final epoch = _epoch;
    try {
      try {
        final me = await IapKit.call('GET', '/iap/me');
        if (epoch != _epoch) return; // 그사이 로그아웃했다
        if (me is Map<String, dynamic>) {
          EntitlementStore.instance.apply(me);
          synced = true;
        }
      } catch (_) {
        // 서버에 닿지 못하면 지난번 값으로 둔다. 다만 만료가 지난 구독 권한은 끈다
        if (epoch == _epoch) EntitlementStore.instance.expireIfStale();
        return;
      }
      final ids = {for (final p in EntitlementStore.instance.products) if (p.route == iapRoute) p.productId};
      if (ids.isEmpty || !await _store.isAvailable()) return;
      final res = await _store.queryProductDetails(ids);
      if (epoch != _epoch) return;
      // 구글은 구독 하나에 요금제마다 한 줄씩 온다(상품 ID가 같다). 상품 ID로는 첫 줄만 남기고, 요금제는 따로 모은다
      details = {for (final d in res.productDetails.reversed) d.id: d};
      final subs = {for (final p in EntitlementStore.instance.products) if (p.kind == 'subscription') p.productId};
      plans = [for (final d in res.productDetails) if (subs.contains(d.id)) ?iapPlanOf(d)]..sort((a, b) => a.period.compareTo(b.period));
    } catch (_) {
      // 스토어에 닿지 못했다: 상품 없이 둔다
    } finally {
      // 세대가 바뀌었으면 loading은 reset이 이미 풀었고, 새 계정의 refresh가 다시 잡았을 수 있다. 건드리지 않는다
      if (epoch == _epoch) {
        loading = false;
        notifyListeners();
        if (_refreshAgain) {
          _refreshAgain = false;
          unawaited(refresh());
        }
      }
    }
  }

  /// plan: 구독은 고른 요금제를 넘긴다(구글은 요금제마다 스토어 상품 줄이 다르다)
  /// target: 한 번 사는 상품이 붙을 대상(없으면 IapKit.defaultTarget). 서버에 결제 의도로 남기고, 스토어에는 계정마다 하나인 계정 연결 값만 넘긴다(ADR-0002 D1·D7)
  Future<void> buy(IapProduct product, {IapPlan? plan, String? target}) async {
    final d = plan?.details ?? details[product.productId];
    final once = product.kind != 'subscription';
    if (busy) return;
    if (!EntitlementStore.instance.sales) {
      // 서버가 새 판매를 막아 뒀다. 결제창을 띄우지 않는다(띄우면 돈이 나간다). 다시 열렸는지는 받아 둬 다음에 누르면 된다
      _done(IapResult.rejected, IapKit.text('sales_paused'));
      unawaited(refresh());
      return;
    }
    if (d == null || (!once && EntitlementStore.instance.accountToken.isEmpty)) {
      // 스토어 상품 정보나 계정 연결 값을 아직 받지 못했다. 말없이 끝내면 버튼이 고장 난 것처럼 보인다: 알리고 다시 받아 둔다
      couldNotStart();
      return;
    }
    _busy(true);
    _active = product.productId;
    final epoch = _epoch;
    try {
      String? account = EntitlementStore.instance.accountToken;
      if (once) {
        final to = target ?? IapKit.defaultTarget();
        try {
          final t = await intent(to, units: product.units);
          // 기다리는 사이 로그아웃했다: 앞 계정의 결제를 새 계정 위에서 잇지 않는다. 버튼·결과는 reset이 이미 새로 했다
          // (남은 앞 계정의 의도는 서버가 보관 시간 뒤 지운다. 지금 토큰은 새 계정이라 풀 수 없다)
          if (epoch != _epoch) return;
          account = t?.token;
          _reservation = t?.reservation;
        } on IapApiError catch (e) {
          if (e.code == 'iap_cap_full') {
            // 다른 기기에서 그사이 샀다(상한에 닿았거나, 고른 상품이 남은 수량보다 많다). 결제창을 띄우지 않고 수량을 다시 받는다.
            // 문구는 서버가 앱 규칙(Rules.Messages)으로 정해 준다
            await refresh();
            _done(IapResult.rejected, e.message);
            return;
          }
          if (e.code == 'iap_sales_paused') {
            // 앱이 받아 둔 값은 열려 있었는데 그사이 서버가 판매를 막았다. 결제창을 띄우지 않고 상태를 다시 받는다
            await refresh();
            _done(IapResult.rejected, e.message);
            return;
          }
          if (e.code == 'iap_target_busy') {
            // 실패가 아니라 앞 결제가 끝나기를 기다리는 상태다(이 기기의 결제 대기이거나 다른 기기의 결제). 앱이 오류처럼 보이지 않게 대기로 알린다
            _done(IapResult.pending, e.message);
            return;
          }
          rethrow;
        }
        _target = to;
        _buying = product.productId;
        unawaited(_saveBuying());
      }
      if (account == null || account.isEmpty) {
        _failStart(); // 기기에 남긴 결제(_saveBuying)도 지운다. 남기면 뒤에 같은 상품의 옛 거래에 이번 대상이 붙는다
        return;
      }
      // 계정 연결 값을 스토어에 넘긴다(애플 appAccountToken, 구글 obfuscatedAccountId). 서버가 이 값으로 누구의 구매인지 본다
      final param = PurchaseParam(productDetails: d, applicationUserName: account);
      _sheetUp = true;
      // 결제창을 띄우지 못하면 false가 온다(구글 launchBillingFlow가 OK가 아님). 이때는 구매 스트림이 오지 않을 수 있어 여기서 끝낸다
      final started = product.kind == 'subscription'
          ? await _store.buyNonConsumable(purchaseParam: param)
          // 안드로이드 소비는 서버가 한다(autoConsume을 끈다). iOS 플러그인은 true만 받는다(디버그 빌드 assert). iOS는 앱이 거래를 끝낸다
          : await _store.buyConsumable(purchaseParam: param, autoConsume: Platform.isIOS);
      if (!started) _failStart();
    } on PlatformException catch (e) {
      // iOS: 같은 상품에 끝내지 않은 거래가 있으면 새 결제를 받지 않는다(서버가 404·503이라 앱이 끝내지 않은 거래).
      // 그 거래는 앱을 다시 켜야 스트림으로 다시 오므로, 여기서 꺼내 서버에 다시 내고 결과대로 끝낸다
      if (Platform.isIOS && e.code == 'storekit_duplicate_product_object') {
        unawaited(_release());
        _buying = null;
        _target = null;
        unawaited(_clearBuying());
        final cleared = await _resubmitIos();
        _done(
          IapResult.retryLater,
          IapKit.text(cleared ? 'unfinished_cleared' : 'unfinished_left'),
        );
        return;
      }
      _failStart();
    } catch (_) {
      _failStart();
    }
  }

  /// 지금 결제가 취소·실패했다. 뒤에 같은 상품의 옛 거래를 다시 낼 때 이번 대상이 붙지 않게 비운다. 지금 결제였으면 true
  bool _forgetBuying(String productId) {
    if (productId != _buying) return false;
    _buying = null;
    _target = null;
    unawaited(_clearBuying());
    return true;
  }

  /// 다른 상품의 결제가 버튼을 잠그고 진행 중인지(복원 중은 아님). iOS는 앱을 켤 때 끝내지 않은 옛 거래를 한꺼번에 주는데,
  /// 그 결과로 진행 중인 결제의 버튼을 풀면 연타로 두 번째 결제가 들어간다
  /// 안드로이드의 취소·오류 이벤트는 상품 ID가 빈 값으로 온다(구글이 구매 목록을 주지 않는다). 어느 상품인지 모르는 이벤트는 지금 결제의 것으로 본다
  /// 구독끼리는 다른 상품으로 보지 않는다. 같은 스토어 계정이 이미 구독 중이면(다른 앱 계정에 연결된 구독 포함) 애플은 새로 고른 주기 대신
  /// 지금 쓰는 구독의 거래를 돌려준다. 그 결과(예: 409 iap_other_account, "구매 복원으로 옮길 수 있어요")를 버리면 버튼이 잠긴 채 남는다(실기기 QA 2026-12-17).
  /// 구독은 한 그룹 안에서 서로 바뀔 뿐 두 번 결제되지 않아 버튼을 풀어도 연타 위험이 없다
  bool _othersBusy(String productId) =>
      busy && !_restoring && _active != null && productId.isNotEmpty && _active != productId && !(_isSubscription(_active!) && _isSubscription(productId));

  /// 구글이 새 결제를 "이미 가진 상품"으로 거절했는지. 플러그인은 응답 코드를 오류 문구로 넘긴다(BillingResponse.itemAlreadyOwned)
  bool _alreadyOwned(PurchaseDetails d) => d.error?.message.contains('itemAlreadyOwned') ?? false;

  bool _isSubscription(String productId) =>
      EntitlementStore.instance.products.any((p) => p.productId == productId && p.kind == 'subscription');

  /// 취소·오류 이벤트가 가리키는 상품. 상품 ID가 비었고 결제 중이면 지금 결제의 상품이다
  String _eventProduct(PurchaseDetails d) => d.productID.isEmpty && busy && !_restoring ? (_active ?? '') : d.productID;

  /// 결제를 시작할 수 없을 때(상품 정보를 받지 못함 등) 화면에 알린다. 상품과 권한은 다시 받아 둬 다음 시도가 되게 한다
  void couldNotStart() {
    _done(IapResult.retryLater, IapKit.text('start_failed'));
    unawaited(refresh());
  }

  void _failStart() {
    unawaited(_release());
    _buying = null;
    _target = null;
    unawaited(_clearBuying());
    _done(IapResult.retryLater, IapKit.text('start_failed'));
  }

  /// iOS: 끝내지 않은 거래(StoreKit 2 Transaction.unfinished)를 서버에 다시 내고, 끝내도 되는 것만 끝낸다.
  /// 전부 끝냈으면 true. 하나라도 남았으면(서버가 404·503 등) false: 같은 상품은 그 거래가 끝날 때까지 새로 살 수 없다
  Future<bool> _resubmitIos() async {
    var cleared = true;
    try {
      for (final t in await SK2Transaction.unfinishedTransactions()) {
        final proof = t.receiptData ?? '';
        if (proof.isEmpty) continue;
        final d = SK2PurchaseDetails(
          productID: t.productId,
          purchaseID: t.id,
          verificationData: PurchaseVerificationData(localVerificationData: t.jsonRepresentation ?? '', serverVerificationData: proof, source: kIAPSource),
          transactionDate: t.purchaseDate,
          status: PurchaseStatus.purchased,
          appAccountToken: t.appAccountToken,
          sk2Transaction: t,
        );
        final result = await _submit(d, restore: false);
        if (result.$2) {
          await _store.completePurchase(d);
        } else {
          cleared = false;
        }
      }
    } catch (_) {
      // 스토어에 닿지 못했다. 앱을 다시 켜면 스트림으로 다시 온다
      cleared = false;
    }
    return cleared;
  }

  /// 한 번 사는 상품의 결제를 시작하기 직전에 서버에 결제 의도를 남긴다. 스토어에 넘길 계정 연결 값과 의도 번호를 받는다. 받지 못하면 null.
  /// 계정 연결 값은 계정마다 하나다. 어느 대상의 구매인지는 서버가 의도로 찾는다(애플·구글 모두 이 값을 계정 식별자로 쓰라고 한다).
  /// 상한에 닿았으면 409 iap_cap_full, 다른 기기가 결제 중이라 넘칠 수 있으면 409 iap_target_busy, 서버가 새 판매를 막았으면 409 iap_sales_paused(IapApiError로 던진다)
  Future<({String token, String? reservation})?> intent(String target, {int units = 1}) async {
    try {
      final res = await IapKit.call('POST', '/iap/intent', {if (target.isNotEmpty) 'target': target, 'units': units});
      if (res is! Map || res['token'] is! String) return null;
      return (token: res['token'] as String, reservation: res['reservation'] is String ? res['reservation'] as String : null);
    } on IapApiError catch (e) {
      if (e.code == 'iap_cap_full' || e.code == 'iap_target_busy' || e.code == 'iap_sales_paused') rethrow;
      return null;
    } catch (_) {
      return null;
    }
  }

  /// 결제 의도를 지운다(결제를 취소·실패했을 때). 못 지워도 상한을 잡는 예약은 Rules.Hold가 지나면 풀리고, 의도는 Rules.Keep이 지나면 지워진다
  Future<void> _release() async {
    final r = _reservation;
    _reservation = null;
    if (r == null) return;
    try {
      await IapKit.call('POST', '/iap/intent/release', {'reservation': r});
    } catch (_) {}
  }

  Future<void> _saveBuying() async {
    final product = _buying;
    if (product == null) return;
    try {
      await IapKit.storage.set(_buyingKey, jsonEncode({'product': product, 'target': _target, 'reservation': _reservation}));
    } catch (_) {}
  }

  Future<void> _clearBuying() async {
    try {
      await IapKit.storage.remove(_buyingKey);
    } catch (_) {}
  }

  /// 기기에 남긴 결제가 이 상품의 것이면 그 대상과 의도 번호. 없거나 다른 상품이면 null
  Future<({String? target, String? reservation})?> _savedBuying(String productId) async {
    try {
      final raw = await IapKit.storage.get(_buyingKey);
      if (raw == null) return null;
      final m = jsonDecode(raw);
      if (m is! Map || m['product'] != productId) return null;
      final t = m['target'], r = m['reservation'];
      return (target: t is String ? t : null, reservation: r is String ? r : null);
    } catch (_) {
      return null;
    }
  }

  /// 구독을 팔기 전에 묻는다: 이 앱 계정에는 구독이 없는데 기기의 스토어 계정에는 지금 이용 중인 구독이 있는지.
  /// 대개 다른 앱 계정에 연결된 구독이다. 그대로 사면 스토어는 새 구독을 만들지 않고(애플은 요금제 변경 예약, 구글은 거절) 서버는 409로 거절한다.
  /// 참이면 결제창 대신 [restorePurchases]로 옮길지 물어본다. 기기에 있는 값만 보며, 스토어에 닿지 못하면 거짓이다(파는 일을 막지 않는다).
  /// 이미 끝난 구독은 보이지 않는다. 그때는 결제 뒤의 [lastMovable]이 알려 준다
  Future<bool> storeHasSubscription() async {
    if (!IapKit.enabled || (EntitlementStore.instance.subscription?.active ?? false)) return false;
    try {
      final Future<List<String>> held;
      if (_android) {
        held = (pastPurchasesForTest?.call() ??
                _store.getPlatformAddition<InAppPurchaseAndroidPlatformAddition>().queryPastPurchases().then((r) => r.pastPurchases))
            .then((l) => [for (final p in l) if (p.status == PurchaseStatus.purchased) p.productID]);
      } else if (currentProductsForTest != null) {
        held = currentProductsForTest!();
      } else if (Platform.isIOS) {
        held = SK2Transaction.currentEntitlements().then((l) => [for (final t in l) t.productId]);
      } else {
        return false;
      }
      return (await held.timeout(const Duration(seconds: 3))).any(_isSubscription);
    } catch (_) {
      return false;
    }
  }

  /// 구매 복원: 스토어가 이 스토어 계정의 구매를 다시 준다. 구독이 다른 계정에 있었으면 이 계정으로 옮겨진다(D8)
  Future<void> restorePurchases() async {
    if (busy) return;
    _busy(true);
    _restoring = true;
    try {
      await _store.restorePurchases(applicationUserName: EntitlementStore.instance.accountToken);
      // 복원할 것이 없으면 스토어가 아무것도 보내지 않는다. 잠깐 기다렸다가 끝낸다
      final epoch = _epoch;
      await Future<void>.delayed(const Duration(seconds: 3));
      // 받은 거래를 서버에 내는 중이면(느린 망) 끝날 때까지 기다린다(최대 30초). 먼저 "복원할 것이 없어요"를 보이지 않게
      for (var i = 0; i < 60 && _submitting > 0 && epoch == _epoch; i++) {
        await Future<void>.delayed(const Duration(milliseconds: 500));
      }
      // 그사이 계정이 바뀌었으면 새 계정의 작업을 끝내지 않는다
      if (busy && epoch == _epoch) _done(lastResult ?? IapResult.inactive, lastMessage ?? IapKit.text('nothing_to_restore'));
    } catch (_) {
      _done(IapResult.retryLater, IapKit.text('restore_failed'));
    } finally {
      _restoring = false;
    }
  }

  Future<void> _onPurchases(List<PurchaseDetails> list) async {
    for (final d in list) {
      await _handle(d);
    }
  }

  /// 시험용: 스토어가 준 구매 한 건을 처리한다(스토어 플러그인 없이 서버 응답별 결과를 확인한다)
  @visibleForTesting
  Future<void> handleForTest(PurchaseDetails d) => _handle(d);

  @visibleForTesting
  void resumeForTest() => _onResume();

  @visibleForTesting
  bool get unsentForTest => _unsent;

  Future<void> _handle(PurchaseDetails d) async {
    switch (d.status) {
      case PurchaseStatus.pending:
        // 결제가 아직 끝나지 않았다(편의점 결제, 보호자 승인 등). 끝나면 스토어가 다시 알려 주고 그때 서버에 낸다.
        // 결제 의도는 지우지 않는다. 앱을 닫아도 서버가 스토어 알림과 의도를 맞춰 대상을 찾는다(Rules.Keep, 기본 8일).
        // 버튼을 풀어 화면을 떠날 수 있게 한다
        if (d.productID.isNotEmpty) _pendingProducts.add(d.productID);
        if (!_othersBusy(d.productID)) _done(IapResult.pending, IapKit.text('pending'));
        return;
      case PurchaseStatus.canceled:
        if (Platform.isIOS && d.pendingCompletePurchase) await _store.completePurchase(d);
        final product = _eventProduct(d);
        // 대기 중인 상품을 다시 사려다 닫았다: 앞 결제는 그대로 기다리는 중이다. 진행 중인 결제가 없을 때 온 취소는 대기 결제 자체가 끝난 것이다
        final stillPending = busy && _pendingProducts.contains(product);
        if (!busy) _pendingProducts.remove(product);
        // 지금 결제의 취소일 때만 의도를 푼다. 다른 상품의 옛 취소가 진행 중인 결제의 의도를 지우지 않게
        if (_forgetBuying(product)) unawaited(_release());
        if (!_othersBusy(d.productID)) _done(stillPending ? IapResult.pending : IapResult.rejected, stillPending ? IapKit.text('pending') : null);
        return;
      case PurchaseStatus.error:
        if (Platform.isIOS && d.pendingCompletePurchase) await _store.completePurchase(d);
        if (_othersBusy(d.productID)) {
          if (_forgetBuying(_eventProduct(d))) unawaited(_release());
          return;
        }
        // 안드로이드: 서버가 아직 소비하지 못한 같은 상품의 지난 구매가 있으면 구글이 새 결제를 "이미 가진 상품"으로 거절한다.
        // "결제가 이뤄지지 않았어요"만 보이면 돈이 나갔다고 오해하고, 복구는 앱을 다시 켤 때까지 돌지 않는다. 바로 꺼내 서버에 다시 낸다.
        // 지금 결제의 대상·의도는 재제출이 끝난 뒤에 지운다. 먼저 지우면 지난 구매가 기본 대상으로 들어간다(리뷰 2026-12-01)
        var message = IapKit.text('not_paid');
        var movable = false;
        final product = _eventProduct(d);
        if (!busy) _pendingProducts.remove(product);
        if (_android && !_restoring) {
          final epoch = _epoch;
          final r = await _resubmitAndroid(force: true);
          if (epoch != _epoch) return; // 그사이 로그아웃했다. 새 계정의 버튼과 문구를 건드리지 않는다
          // 서버가 받아 끝낸 것만 "확인했어요"라고 한다. 남은 것이 있으면 아직 새로 살 수 없다고 알린다
          if (r.sent > 0) {
            message = IapKit.text(r.left == 0 ? 'unfinished_cleared' : 'unfinished_left');
          } else if (_alreadyOwned(d)) {
            // 다시 낼 구매가 없는데 구글이 "이미 가진 상품"이라 한다: 이미 확인된 구매가 이 구글 계정에 있다.
            // 대개 다른 앱 계정에 연결된 구독이다(그 계정의 서버가 확인했다). 이 계정의 것이면 상태를 다시 읽어 보인다
            message = IapKit.text('owned_elsewhere');
            movable = _isSubscription(product);
            unawaited(refresh());
          }
        }
        if (_forgetBuying(product)) unawaited(_release());
        _done(IapResult.retryLater, message, movable: movable);
        return;
      case PurchaseStatus.purchased:
      case PurchaseStatus.restored:
        _pendingProducts.remove(d.productID);
        final epoch = _epoch;
        _submitting++;
        final (IapResult, bool, String?, bool) result;
        try {
          result = await _submit(d, restore: _restoring || d.status == PurchaseStatus.restored);
        } finally {
          _submitting--;
        }
        final finish = result.$2;
        // 애플만 앱이 거래를 끝낸다. 안드로이드는 서버가 확인·소비한다
        if (finish && Platform.isIOS && d.pendingCompletePurchase) await _store.completePurchase(d);
        // 계정이 바뀌었으면 앞 계정의 결과 문구를 보이지 않는다. 다른 상품을 사는 중이면 그 결제의 버튼을 풀지 않는다
        if (epoch == _epoch && !_othersBusy(d.productID)) _done(result.$1, result.$3, movable: result.$4);
    }
  }

  /// 구매 증거를 서버에 낸다. (결과, 거래를 끝내도 되는지, 사용자에게 보일 말, 복원으로 옮길 수 있는 거절인지)
  Future<(IapResult, bool, String?, bool)> _submit(PurchaseDetails d, {required bool restore}) async {
    final epoch = _epoch;
    final r = await _submitOnce(d, restore: restore);
    // 안드로이드: 서버가 끝내도 된다고 답하지 않았으면 앱이 켜져 있는 동안 다시 낸다(구매 스트림은 다시 주지 않는다)
    if (_android && !r.$2 && epoch == _epoch) _scheduleRetry();
    return r;
  }

  Future<(IapResult, bool, String?, bool)> _submitOnce(PurchaseDetails d, {required bool restore}) async {
    final proof = d.verificationData.serverVerificationData;
    if (proof.isEmpty) return (IapResult.retryLater, false, IapKit.text('submit_failed'), false);
    final epoch = _epoch;
    try {
      final current = d.productID == _buying;
      // 대상과 의도 번호: 지금 산 상품이면 고른 것, 아니면 기기에 남긴 그 상품의 결제(앱이 꺼졌다 켜진 경우), 둘 다 없으면 기본 대상.
      // 서버는 의도 번호를 먼저 보고, 결제보다 뒤에 남긴 번호는 쓰지 않는다(옛 거래가 지금 결제의 번호를 가져가지 않게)
      var target = current ? _target : null;
      var reservation = current ? _reservation : null;
      var saved = false;
      if (!current) {
        final s = await _savedBuying(d.productID);
        if (s != null) {
          (target, reservation, saved) = (s.target, s.reservation, true);
        }
      }
      target ??= IapKit.defaultTarget();
      final res = await IapKit.call('POST', '/iap/purchases', {'route': iapRoute, 'productId': d.productID, 'proof': proof, 'restore': restore, if (target.isNotEmpty) 'target': target, 'reservation': ?reservation});
      if (res is! Map<String, dynamic>) {
        // 202: 결제가 아직 끝나지 않았다
        return (IapResult.pending, false, IapKit.text('checking'), false);
      }
      if (epoch != _epoch) {
        // 그사이 로그아웃했다. 서버는 앞 계정으로 처리를 마쳤으니 거래는 끝내고, 결과는 지금 계정의 상태에 넣지 않는다
        return (IapResult.retryLater, true, null, false);
      }
      EntitlementStore.instance.apply(res);
      if (current) {
        _reservation = null; // 서버가 제출을 처리하며 의도를 지웠다
        _buying = null;
      }
      if (current || saved) unawaited(_clearBuying());
      if (res['overCap'] == true) {
        // 다른 기기에서 먼저 상한까지 샀다. 이번 결제는 반영하지 않고 돌려준다(자세한 안내는 알림함과 창, 고지 T15)
        return (IapResult.granted, true, IapKit.text('over_cap'), false);
      }
      return switch (res['status']) {
        // 지금 산 결제인데 already: 스토어 알림이 앱 제출보다 먼저 서버에 닿아 줄을 만들어 둔 것이다(지급은 같다).
        // 화면은 granted를 보고 결제 완료를 알리므로 새 결제로 돌려준다. 복원, 앱을 켤 때 다시 낸 옛 거래는 그대로 already
        'already' when current && !restore && _justBought(d) => (IapResult.granted, true, null, false),
        'already' => (IapResult.already, true, restore ? IapKit.text('restored') : null, false),
        'inactive' => (IapResult.inactive, true, IapKit.text('expired'), false),
        _ => (IapResult.granted, true, restore ? IapKit.text('restored') : null, false),
      };
    } on IapApiError catch (e) {
      final finish = iapShouldFinish(status: e.status, code: e.code);
      // 한 번 사는 상품도 같은 코드로 거절되지만 옮길 수 없다. 구독만 복원으로 옮긴다
      final movable = !restore && e.code == 'iap_other_account' && _isSubscription(d.productID);
      return (finish ? IapResult.rejected : IapResult.retryLater, finish, e.message, movable);
    } catch (_) {
      return (IapResult.retryLater, false, IapKit.text('submit_failed'), false);
    }
  }

  /// 방금 결제한 거래인지. 스토어가 준 거래 시각(밀리초)이 10분 안이면 그렇다. 시각을 모르면 지금 산 상품이라는 것만 믿는다.
  /// 이미 구독 중인 상품을 다시 사려 할 때 스토어가 옛 거래를 돌려주는 경우를 새 결제로 보지 않으려는 것
  static const _freshPurchase = Duration(minutes: 10);
  bool _justBought(PurchaseDetails d) {
    final at = int.tryParse(d.transactionDate ?? '');
    if (at == null) return true;
    return DateTime.now().difference(DateTime.fromMillisecondsSinceEpoch(at)).abs() < _freshPurchase;
  }

  void _busy(bool v) {
    busy = v;
    if (v) {
      // 새 작업을 시작한다: 이전 작업의 결과가 이번 결과처럼 보이지 않게 비운다(복원은 끝날 때 lastResult를 본다)
      lastResult = null;
      lastMessage = null;
      lastMovable = false;
    }
    notifyListeners();
  }

  /// 결제 화면·시트를 열 때: 이전 작업의 결과 문구가 처음부터 보이지 않게 비운다. 진행 중이면 그대로 둔다.
  /// 결제 대기(pending)는 끝난 결과가 아니라 아직 기다리는 상태라 남긴다("이 화면을 닫아도 돼요"라고 안내했다).
  /// initState에서 부르므로 알리지 않는다
  void clearResult() {
    if (busy || lastResult == IapResult.pending) return;
    lastResult = null;
    lastMessage = null;
    lastMovable = false;
  }

  void _done(IapResult r, String? message, {bool movable = false}) {
    _busyTimer?.cancel();
    _sheetUp = false;
    busy = false;
    lastResult = r;
    lastMessage = message;
    lastMovable = movable;
    notifyListeners();
  }
}
