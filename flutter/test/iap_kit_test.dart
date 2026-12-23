// 결제 키트 시험: 특정 앱 없이, 대상이 없는 앱(계정 전체에 붙는 상품)으로 돈다.
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iap_kit/iap_kit.dart';
import 'package:in_app_purchase/in_app_purchase.dart';
import 'package:in_app_purchase_android/billing_client_wrappers.dart' show PurchaseStateWrapper, PurchaseWrapper;
import 'package:in_app_purchase_android/in_app_purchase_android.dart' show GooglePlayPurchaseDetails;

void main() {
  setUp(() async {
    await EntitlementStore.instance.clear();
    IapKit.messages = const {};
    IapKit.locale = 'ko';
  });

  test('구독 상태 문구: 기본은 한국어, configure의 messages로 바꾼다', () {
    final base = DateTime.now().add(const Duration(days: 30));
    IapSubscription sub({bool active = true, bool autoRenew = true}) =>
        IapSubscription(route: 'google', productId: 'pro', state: 'paid', active: active, autoRenew: autoRenew, expiresAt: base);
    expect((sub().statusLabel, sub(autoRenew: false).statusLabel, sub(active: false).statusLabel), ('이용 중', '해지 예약', '이용하고 있지 않아요'));
    // 결제 재시도 중: 권한은 없지만 끝난 구독이 아니다
    final retry = IapSubscription.from({'route': 'apple', 'productId': 'pro', 'state': 'inactive', 'active': false, 'autoRenew': true,
        'expiresAt': base.toIso8601String(), 'billingRetry': true})!;
    expect((retry.billingRetry, retry.statusLabel, retry.nextProductId), (true, '결제 확인 필요', ''));
    // 요금제 변경 예약: 지금 상품은 그대로이고 다음 상품만 실린다. 상태는 이용 중
    final next = IapSubscription.from({'route': 'apple', 'productId': 'month', 'state': 'paid', 'active': true, 'autoRenew': true,
        'expiresAt': base.toIso8601String(), 'nextProductId': 'year'})!;
    expect((next.productId, next.nextProductId, next.statusLabel), ('month', 'year', '이용 중'));
    addTearDown(() => IapKit.messages = const {});
    IapKit.messages = const {'status_active': 'Active'};
    expect((sub().statusLabel, sub(autoRenew: false).statusLabel), ('Active', '해지 예약'));
  });

  test('기본 문구: 한국어·영어 묶음의 키가 같고, locale로 고른다(기본은 한국어)', () {
    expect(defaultMessagesEn.keys.toSet(), defaultMessages.keys.toSet());
    expect(defaultMessagesEn.values.every((v) => v.isNotEmpty), isTrue);
    expect(IapKit.text('restored'), defaultMessages['restored']);
    IapKit.locale = 'en';
    expect(IapKit.text('restored'), defaultMessagesEn['restored']);
    IapKit.messages = const {'restored': 'Done.'};
    expect(IapKit.text('restored'), 'Done.');
    IapKit.locale = 'fr';
    IapKit.messages = const {};
    expect(IapKit.text('restored'), defaultMessages['restored']);
  });

  test('서버 응답 반영: 권한 이름과 대상별 수량을 그대로, 대상이 없는 앱은 키가 빈 문자열', () {
    final e = EntitlementStore.instance;
    e.apply({
      'entitlements': ['pro', 3, 'ad_free'],
      'unitsByTarget': {'': 5, 'zero': 0},
      'capPerTarget': 0,
      'products': [
        {'route': 'google', 'productId': 'coins10', 'kind': 'product', 'units': 10},
        {'route': 'google', 'productId': 'pro', 'kind': 'subscription', 'entitlement': 'pro'},
      ],
    }, save: false);
    expect(e.entitlements, {'pro', 'ad_free'}); // 문자열이 아닌 값은 버린다
    expect((e.has('pro'), e.has('plus'), e.unitsFor(''), e.unitsTotal, e.capPerTarget), (true, false, 5, 5, 0));
    expect(e.unitsByTarget.containsKey('zero'), isFalse, reason: '0은 버린다');
    expect(e.products.first.units, 10);
    // 구매 응답에는 상품 목록이 없다. 있는 칸만 바꾼다
    e.apply({'status': 'granted', 'unitsByTarget': {'': 15}}, save: false);
    expect((e.unitsFor(''), e.products.length, e.has('pro')), (15, 2, true));
  });

  test('기기 사본: 저장했다가 다시 읽고, 만료가 지난 구독의 권한은 서버 확인 전까지 끈다', () async {
    final e = EntitlementStore.instance;
    e.apply({
      'entitlements': ['pro'],
      'unitsByTarget': {'': 2},
      'subscription': {'route': 'google', 'productId': 'pro', 'state': 'paid', 'active': true, 'autoRenew': true, 'expiresAt': '2000-01-01T00:00:00Z'},
    });
    await Future<void>.delayed(Duration.zero); // 저장은 기다리지 않고 돈다
    e
      ..entitlements = const {}
      ..unitsByTarget = const {};
    await e.restore();
    expect(e.unitsFor(''), 2);
    expect(e.has('pro'), isFalse, reason: '2000년에 끝난 구독');
  });

  test('오프라인: 서버에 닿지 못하면 만료가 지난 권한을 끄고, 서버 값이 있으면 기기 시계로 끄지 않는다', () {
    final e = EntitlementStore.instance;
    final sub = {'route': 'google', 'productId': 'pro', 'state': 'paid', 'active': true, 'autoRenew': true};
    // 앱을 켠 뒤 만료일이 지났고 서버에 닿지 못했다
    e.apply({'entitlements': ['pro'], 'subscription': {...sub, 'expiresAt': '2000-01-01T00:00:00Z'}}, save: false);
    expect(e.has('pro'), isTrue, reason: '서버가 준 값은 그대로 쓴다');
    e.expireIfStale();
    expect(e.has('pro'), isFalse);
    // 아직 남은 구독은 그대로
    e.apply({'entitlements': ['pro'], 'subscription': {...sub, 'expiresAt': '2999-01-01T00:00:00Z'}}, save: false);
    e.expireIfStale();
    expect(e.has('pro'), isTrue);
  });

  test('운영자 지급: 서버가 준 지급을 읽고, 오프라인에서는 지급의 기한까지 권한을 믿는다', () async {
    final e = EntitlementStore.instance;
    final ended = {'route': 'google', 'productId': 'pro', 'state': 'inactive', 'active': false, 'autoRenew': false, 'expiresAt': '2000-01-01T00:00:00Z'};
    // 끝난 구독이 있어도 기한 없는 지급이 있으면 권한을 끄지 않는다
    e.apply({'entitlements': ['pro'], 'subscription': ended, 'grants': [{'entitlement': 'pro', 'expiresAt': null, 'grantedAt': '2026-12-18T00:00:00Z'}, 'x']}, save: false);
    expect((e.grants.length, e.grantFor('pro')?.expiresAt, e.grantFor('plus')), (1, null, null));
    e.expireIfStale();
    expect(e.has('pro'), isTrue);
    // 기한이 남은 지급, 지난 지급
    e.apply({'entitlements': ['pro'], 'subscription': null, 'grants': [{'entitlement': 'pro', 'expiresAt': '2999-01-01T00:00:00Z'}]}, save: false);
    e.expireIfStale();
    expect(e.has('pro'), isTrue);
    e.apply({'entitlements': ['pro'], 'subscription': null, 'grants': [{'entitlement': 'pro', 'expiresAt': '2000-01-01T00:00:00Z'}]}, save: false);
    e.expireIfStale();
    expect(e.has('pro'), isFalse, reason: '지급만 있었고 기한이 지났다');
    // 기기에 저장했다가 다시 읽는다
    e.apply({'entitlements': ['pro'], 'subscription': null, 'grants': [{'entitlement': 'pro', 'expiresAt': null}]});
    await Future<void>.delayed(Duration.zero);
    e
      ..entitlements = const {}
      ..grants = const [];
    await e.restore();
    expect((e.has('pro'), e.grantFor('pro') != null), (true, true));
    // 옛 서버는 grants를 주지 않는다: 그대로 둔다. 로그아웃하면 비운다
    e.apply({'entitlements': ['pro']}, save: false);
    expect(e.grants.length, 1);
    await e.clear();
    expect(e.grants, isEmpty);
  });

  test('거래를 끝내도 되는 때', () {
    expect(iapShouldFinish(status: 200), isTrue);
    expect(iapShouldFinish(status: 409, code: 'iap_cap_full'), isTrue);
    expect(iapShouldFinish(status: 422, code: 'iap_target_missing'), isFalse, reason: '대상을 붙여 다시 낸다');
    expect(iapShouldFinish(status: 422, code: 'iap_bad_proof'), isFalse);
    expect(iapShouldFinish(status: 503), isFalse);
  });

  test('문구: 앱이 바꾼 것을 먼저, 없으면 키트 기본 문구', () {
    expect(IapKit.text('restored'), defaultMessages['restored']);
    IapKit.messages = const {'restored': 'Restored.'};
    expect(IapKit.text('restored'), 'Restored.');
    expect(IapKit.text('pending'), defaultMessages['pending']);
  });

  group('고지·구매 내역·갱신 시각', () {
    // 서버 응답을 흉내 낸다. 길마다 돌려줄 것(값이나 던질 것)
    void serve(Map<String, Object? Function(Object? body)> routes) => IapKit.configure(
          enabled: true,
          storage: IapKit.storage,
          api: (method, path, [body]) async {
            final f = routes['$method $path'];
            if (f == null) throw const IapApiError(404, 'not_found', '');
            return f(body);
          },
        );
    IapNotice n(int id, String kind, String at, {bool read = false}) =>
        IapNotice.from({'id': id, 'kind': kind, 'createdAt': at, if (read) 'readAt': at, 'params': {'route': 'google', 'units': 2, 'target': 'x'}})!;

    test('알림함 읽기: 로그인 안 함과 예전 서버(404)는 null, 그 밖의 실패는 IapNoticesUnavailable', () async {
      serve({'GET /iap/notices': (_) => {'notices': [{'id': 1, 'kind': 'expired'}, {'id': 2}, '깨짐']}});
      final list = (await fetchIapNotices())!;
      expect([for (final x in list) x.id], [1], reason: '종류가 없거나 깨진 줄은 버린다');
      serve({'GET /iap/notices': (_) => throw const IapSignedOut()});
      expect(await fetchIapNotices(), isNull);
      serve({});
      expect(await fetchIapNotices(), isNull);
      serve({'GET /iap/notices': (_) => throw const IapApiError(503, 'iap_unavailable', '')});
      expect(fetchIapNotices(), throwsA(isA<IapNoticesUnavailable>()));
      serve({'GET /iap/notices': (_) => throw StateError('통신 실패')});
      expect(fetchIapNotices(), throwsA(isA<IapNoticesUnavailable>()));
    });

    test('읽음 표시: 서버가 준 안 읽은 수를 반영하고, 실패는 넘어간다', () async {
      Object? sent;
      serve({'POST /iap/notices/read': (b) => {'unread': (sent = b) == null ? 0 : 3}});
      await markIapNoticesRead([7]);
      // 레코드로 묶으면 Map은 같은 객체인지만 본다. 따로 견준다
      expect(sent, {'ids': [7]});
      expect(EntitlementStore.instance.unreadNotices, 3);
      await markIapNoticesRead();
      expect(sent, {'all': true});
      serve({});
      await markIapNoticesRead(); // 던지지 않는다
    });

    test('띄울 고지: 안 읽은 중요한 것 가운데 가장 새것 하나, 앱이 글을 모르는 것은 뺀다', () {
      final list = [
        n(1, 'expired', '2027-01-01T00:00:00Z', read: true),
        n(2, 'payment_failed', '2027-01-02T00:00:00Z'),
        n(3, 'product_over_cap', '2027-01-03T00:00:00Z'),
        n(4, 'cancel_scheduled', '2027-01-04T00:00:00Z'), // 알림함에만
        n(5, 'something_new', '2027-01-05T00:00:00Z'),
      ];
      expect(iapNoticeToShow(list)!.id, 3);
      expect(iapNoticeToShow(list, known: (x) => x.kind != 'product_over_cap')!.id, 2);
      expect(iapNoticeToShow([list[0], list[3], list[4]]), isNull);
      expect((list[2].units, list[2].target, list[2].route, list[2].important, list[3].important), (2, 'x', 'google', true, false));
    });

    test('구매 내역: 날짜가 없는 줄은 버리고, 금액은 통화 코드와 함께 그대로', () async {
      serve({
        'GET /iap/purchases': (_) => {
              'purchases': [
                {'route': 'apple', 'productId': 'coins', 'kind': 'product', 'state': 'paid', 'purchasedAt': '2026-11-19T03:00:00Z', 'units': 10, 'currency': 'USD', 'priceMilli': 1234500},
                {'route': 'google', 'productId': 'pro', 'kind': 'subscription', 'state': 'revoked', 'purchasedAt': '2026-11-19T03:00:00Z', 'revokedAt': '2026-11-20T03:00:00Z', 'currency': 'KRW', 'priceMilli': 3300000},
                {'purchasedAt': '날짜가 아님'},
              ],
            },
      });
      final items = await fetchIapPurchases();
      expect(items.length, 2);
      expect((items[0].price, items[0].units, items[0].target, items[0].refunded), ('1,234.5 USD', 10, '', false));
      expect((items[1].price, items[1].refunded, items[1].revokedAt), ('3,300 KRW', true, DateTime.utc(2026, 11, 20, 3)));
      serve({});
      expect(fetchIapPurchases(), throwsA(isA<IapApiError>()));
    });

    test('갱신 전 알림 시각: 연 구독만, 며칠 전인지는 바꿀 수 있다', () {
      IapSubscription sub({String period = 'year', bool autoRenew = true}) =>
          IapSubscription(route: 'google', productId: 'pro', state: 'paid', active: true, autoRenew: autoRenew, expiresAt: DateTime(2027, 3, 1, 9), period: period);
      final now = DateTime(2027, 1, 1);
      expect(renewalReminderAt(sub(), now), DateTime(2027, 2, 15, 10));
      expect(renewalReminderAt(sub(), now, days: 30, hour: 9), DateTime(2027, 1, 30, 9));
      expect(renewalReminderAt(sub(period: 'month'), now), isNull);
      expect(renewalReminderAt(sub(autoRenew: false), now), isNull);
      expect(renewalReminderAt(sub(), now, days: 0), isNull, reason: '결제일까지 하루도 안 남으면 해지할 틈이 없다');
    });
  });

  // 스토어가 구매를 알려 준 뒤의 처리: 서버 응답마다 사용자에게 보이는 결과와 권한이 어떻게 되는지.
  // 스토어 플러그인은 쓰지 않는다(시험 환경은 iOS·Android가 아니라 거래 끝내기를 부르지 않는다)
  group('구매 결과 처리', () {
    final iap = IapService.instance;
    final sent = <Object?>[];
    void serve(Object? Function(Object? body) purchases) => IapKit.configure(
          enabled: true,
          storage: IapKit.storage,
          api: (method, path, [body]) async {
            if ('$method $path' != 'POST /iap/purchases') throw const IapApiError(404, 'not_found', '');
            sent.add(body);
            return purchases(body);
          },
        );
    PurchaseDetails bought(PurchaseStatus status, {String proof = 'proof-1', String id = 'pro'}) => PurchaseDetails(
          productID: id,
          verificationData: PurchaseVerificationData(localVerificationData: '', serverVerificationData: proof, source: 'test'),
          transactionDate: null,
          status: status,
        );
    setUp(() {
      iap.reset();
      sent.clear();
    });

    test('구매: 서버가 받아 주면 권한이 켜지고, 낸 것은 증거 · 상품 · 복원 아님', () async {
      serve((_) => {'status': 'granted', 'entitlements': ['pro']});
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.granted, null, false));
      expect(EntitlementStore.instance.has('pro'), isTrue);
      final body = sent.single as Map;
      expect((body['productId'], body['proof'], body['restore'], body['route']), ('pro', 'proof-1', false, iapRoute));
    });

    test('복원: 복원으로 내고, 되살아났다고 알린다. 이미 반영된 것도 같다', () async {
      for (final status in ['granted', 'already']) {
        iap.reset();
        sent.clear();
        serve((_) => {'status': status, 'entitlements': ['pro']});
        await iap.handleForTest(bought(PurchaseStatus.restored));
        expect((sent.single as Map)['restore'], isTrue);
        expect(iap.lastResult, status == 'already' ? IapResult.already : IapResult.granted);
        expect(iap.lastMessage, IapKit.text('restored'));
        expect(EntitlementStore.instance.has('pro'), isTrue);
      }
    });

    test('지금 산 결제가 already로 와도(스토어 알림이 먼저 서버에 닿음) 새 결제로 알린다. 옛 거래와 사지 않은 상품은 already 그대로', () async {
      serve((_) => {'status': 'already', 'entitlements': ['pro']});
      final now = DateTime.now().millisecondsSinceEpoch;
      PurchaseDetails at(int? ms) => PurchaseDetails(
            productID: 'pro',
            verificationData: PurchaseVerificationData(localVerificationData: '', serverVerificationData: 'proof-1', source: 'test'),
            transactionDate: ms?.toString(),
            status: PurchaseStatus.purchased,
          );
      // 방금 결제한 거래: granted, 복원 문구 없음
      iap.buyingForTest = 'pro';
      await iap.handleForTest(at(now - 5000));
      expect((iap.lastResult, iap.lastMessage), (IapResult.granted, null));
      // 거래 시각을 모르면 지금 산 상품이라는 것만 믿는다
      iap.reset();
      iap.buyingForTest = 'pro';
      await iap.handleForTest(at(null));
      expect(iap.lastResult, IapResult.granted);
      // 이미 구독 중인 상품을 다시 사려 해 스토어가 옛 거래를 돌려준 경우
      iap.reset();
      iap.buyingForTest = 'pro';
      await iap.handleForTest(at(now - const Duration(hours: 1).inMilliseconds));
      expect(iap.lastResult, IapResult.already);
      // 사는 중이 아닌데 온 거래(앱을 켤 때 다시 낸 것)
      iap.reset();
      await iap.handleForTest(at(now - 5000));
      expect(iap.lastResult, IapResult.already);
    });

    test('연간을 사는데 스토어가 이미 쓰는 월간 구독 거래를 돌려주면(다른 계정에 연결) 그 결과로 버튼을 푼다. 다른 종류 상품의 거래는 그대로 기다린다', () async {
      EntitlementStore.instance.apply({
        'products': [
          {'route': iapRoute, 'productId': 'pro.month', 'kind': 'subscription'},
          {'route': iapRoute, 'productId': 'pro.year', 'kind': 'subscription'},
          {'route': iapRoute, 'productId': 'coins', 'kind': 'product', 'units': 1},
        ],
      }, save: false);
      serve((_) => throw const IapApiError(409, 'iap_other_account', '다른 계정에 연결된 구매예요. 구독은 구매 복원으로 이 계정에 옮길 수 있어요'));
      iap.busy = true;
      iap.activeForTest = 'pro.year';
      await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'pro.month'));
      expect((iap.busy, iap.lastMessage), (false, '다른 계정에 연결된 구매예요. 구독은 구매 복원으로 이 계정에 옮길 수 있어요'));
      expect(iap.lastMovable, isTrue, reason: '앱이 "이 계정으로 옮기기"를 보일 수 있다');
      iap.clearResult();
      expect(iap.lastMovable, isFalse);
      // 한 번 사는 상품은 같은 코드로 거절돼도 옮길 수 없다
      iap.activeForTest = 'coins';
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
      expect((iap.lastResult, iap.lastMovable), (IapResult.rejected, false));
      // 복원까지 거절됐으면 또 옮기라고 하지 않는다
      iap.activeForTest = 'pro.month';
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.restored, id: 'pro.month'));
      expect((iap.lastResult, iap.lastMovable), (IapResult.rejected, false));
      // 구독을 사는 중에 온 한 번 사는 상품의 옛 거래는 지금 결제의 결과가 아니다
      iap.reset();
      serve((_) => {'status': 'granted', 'entitlements': <String>[]});
      iap.busy = true;
      iap.activeForTest = 'pro.year';
      await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
      expect(iap.busy, isTrue);
      iap.reset();
      EntitlementStore.instance.apply({'products': []}, save: false);
    });

    test('끝난 구독의 구매: 권한을 켜지 않고 끝났다고 알린다', () async {
      serve((_) => {'status': 'inactive', 'entitlements': <String>[]});
      await iap.handleForTest(bought(PurchaseStatus.restored));
      expect((iap.lastResult, iap.lastMessage), (IapResult.inactive, IapKit.text('expired')));
      expect(EntitlementStore.instance.has('pro'), isFalse);
    });

    test('서버가 아직 확인 중(202)이면 실패가 아니라 기다리는 중이다', () async {
      serve((_) => null);
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect((iap.lastResult, iap.lastMessage), (IapResult.pending, IapKit.text('checking')));
      expect(EntitlementStore.instance.has('pro'), isFalse);
    });

    test('서버에 닿지 못하거나 잠깐 안 되면 다시 시도, 서버가 거절하면 거절(서버가 준 말 그대로)', () async {
      serve((_) => throw const IapApiError(503, 'unavailable', '잠시 뒤 다시'));
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect((iap.lastResult, iap.lastMessage), (IapResult.retryLater, '잠시 뒤 다시'));
      iap.reset();
      serve((_) => throw const IapApiError(409, 'iap_cap_full', '이미 모두 열었어요'));
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect((iap.lastResult, iap.lastMessage), (IapResult.rejected, '이미 모두 열었어요'));
      iap.reset();
      serve((_) => throw Exception('network'));
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect((iap.lastResult, iap.lastMessage), (IapResult.retryLater, IapKit.text('submit_failed')));
      expect(EntitlementStore.instance.has('pro'), isFalse);
    });

    test('증거가 비었으면 서버에 내지 않는다', () async {
      serve((_) => {'status': 'granted', 'entitlements': ['pro']});
      await iap.handleForTest(bought(PurchaseStatus.purchased, proof: ''));
      expect(sent, isEmpty);
      expect((iap.lastResult, iap.lastMessage), (IapResult.retryLater, IapKit.text('submit_failed')));
    });

    test('결제 대기와 취소: 서버에 내지 않고, 대기는 안내를 · 취소는 말없이 버튼만 푼다', () async {
      serve((_) => fail('서버에 내면 안 된다'));
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.canceled));
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.rejected, null, false));
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.pending));
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.pending, IapKit.text('pending'), false));
      expect(sent, isEmpty);
    });

    test('대기 중에 같은 상품을 다시 사려다 스토어 창을 닫으면 대기 안내가 남는다. 대기 결제가 끝나면 지운다', () async {
      serve((_) => {'status': 'granted', 'entitlements': ['pro']});
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.pending));
      // 다시 사기: 구글이 "Purchase already pending"을 보이고, 닫으면 취소가 온다
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.canceled));
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.pending, IapKit.text('pending'), false));
      // 대기하던 결제가 끝났다: 그 뒤의 취소는 보통 취소다
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect(iap.lastResult, IapResult.granted);
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.canceled));
      expect((iap.lastResult, iap.lastMessage), (IapResult.rejected, null));
      // 진행 중인 결제 없이 온 취소는 대기 결제 자체가 끝난 것이다(보호자 거절 등)
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.pending));
      await iap.handleForTest(bought(PurchaseStatus.canceled));
      expect((iap.lastResult, iap.lastMessage), (IapResult.rejected, null));
      iap.busy = true;
      await iap.handleForTest(bought(PurchaseStatus.canceled));
      expect((iap.lastResult, iap.lastMessage), (IapResult.rejected, null));
    });

    test('이 대상의 결제가 이미 진행 중(iap_target_busy)이면 오류가 아니라 대기로 알린다(서버가 준 말 그대로)', () async {
      IapKit.configure(
        enabled: true,
        storage: IapKit.storage,
        api: (method, path, [body]) async {
          if ('$method $path' == 'POST /iap/intent') throw const IapApiError(409, 'iap_target_busy', '이미 진행 중이에요');
          throw const IapApiError(404, 'not_found', '');
        },
      );
      iap.details = {'coins': ProductDetails(id: 'coins', title: '', description: '', price: '1', rawPrice: 1, currencyCode: 'KRW')};
      await iap.buy(const IapProduct(route: 'google', productId: 'coins', kind: 'product', units: 1), target: '2026');
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.pending, '이미 진행 중이에요', false));
    });

    test('서버가 새 판매를 막았으면(sales:false) 결제창을 띄우지 않고 알린다. 다시 열리면 산다', () async {
      final calls = <String>[];
      var open = false;
      IapKit.configure(
        enabled: true,
        storage: IapKit.storage,
        api: (method, path, [body]) async {
          calls.add('$method $path');
          if ('$method $path' == 'GET /iap/me') return {'sales': open, 'entitlements': <String>[]};
          if ('$method $path' == 'POST /iap/intent') throw const IapApiError(409, 'iap_sales_paused', '지금은 살 수 없어요');
          throw const IapApiError(404, 'not_found', '');
        },
      );
      const coins = IapProduct(route: 'google', productId: 'coins', kind: 'product', units: 1);
      iap.details = {'coins': ProductDetails(id: 'coins', title: '', description: '', price: '1', rawPrice: 1, currencyCode: 'KRW')};
      EntitlementStore.instance.apply({'sales': false}, save: false);
      await iap.buy(coins, target: '2026');
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.rejected, IapKit.text('sales_paused'), false));
      expect(calls, isNot(contains('POST /iap/intent')), reason: '막힌 줄 알면 의도도 남기지 않는다');

      // 앱이 받아 둔 값은 열려 있었는데 서버가 그사이 막은 경우: 의도가 409, 서버가 준 말 그대로
      iap.reset();
      iap.details = {'coins': ProductDetails(id: 'coins', title: '', description: '', price: '1', rawPrice: 1, currencyCode: 'KRW')};
      EntitlementStore.instance.apply({'sales': true}, save: false);
      await iap.buy(coins, target: '2026');
      expect((iap.lastResult, iap.lastMessage, iap.busy), (IapResult.rejected, '지금은 살 수 없어요', false));
      expect(EntitlementStore.instance.sales, isFalse, reason: '거절되면 상태를 다시 받는다');

      // 로그아웃하면 기본값(열림)으로 돌아간다. 옛 서버는 sales를 주지 않는다
      await EntitlementStore.instance.clear();
      expect(EntitlementStore.instance.sales, isTrue);
      EntitlementStore.instance.apply({'entitlements': <String>[]}, save: false);
      expect(EntitlementStore.instance.sales, isTrue);
    });

    // 안드로이드: 통신이 끊겨 제출이 실패한 구매를 앱이 켜진 채로 다시 낸다. 스토어는 가짜(pastPurchasesForTest)로 바꾼다
    test('팔기 전 확인: 이 계정에는 구독이 없는데 스토어 계정에 이용 중인 구독이 있으면 참. 모르면 막지 않는다', () async {
      final e = EntitlementStore.instance;
      serve((_) => null);
      iap.androidForTest = false;
      addTearDown(() {
        iap.androidForTest = null;
        iap.currentProductsForTest = null;
      });
      e.apply({
        'products': [
          {'route': iapRoute, 'productId': 'pro', 'kind': 'subscription'},
          {'route': iapRoute, 'productId': 'coins', 'kind': 'product', 'units': 1},
        ],
      }, save: false);
      iap.currentProductsForTest = () async => ['coins', 'pro'];
      expect(await iap.storeHasSubscription(), isTrue);
      iap.currentProductsForTest = () async => ['coins'];
      expect(await iap.storeHasSubscription(), isFalse, reason: '구독이 아닌 구매');
      iap.currentProductsForTest = () async => throw Exception('store');
      expect(await iap.storeHasSubscription(), isFalse, reason: '스토어에 닿지 못하면 파는 일을 막지 않는다');
      // 이 계정의 구독이면 옮길 것이 없다
      iap.currentProductsForTest = () async => ['pro'];
      e.apply({'subscription': {'route': iapRoute, 'productId': 'pro', 'state': 'paid', 'active': true, 'autoRenew': true, 'expiresAt': '2099-01-01T00:00:00Z'}}, save: false);
      expect(await iap.storeHasSubscription(), isFalse);
    });

    group('안드로이드 다시 내기', () {
      var online = false;
      GooglePlayPurchaseDetails unacked() => GooglePlayPurchaseDetails.fromPurchase(const PurchaseWrapper(
            orderId: 'GPA.1',
            packageName: 'x',
            purchaseTime: 0,
            purchaseToken: 'token-1',
            signature: '',
            products: ['coins'],
            isAutoRenewing: false,
            originalJson: '{}',
            isAcknowledged: false,
            purchaseState: PurchaseStateWrapper.purchased,
          )).single;
      GooglePlayPurchaseDetails acked() => GooglePlayPurchaseDetails.fromPurchase(const PurchaseWrapper(
            orderId: 'GPA.1',
            packageName: 'x',
            purchaseTime: 0,
            purchaseToken: 'token-1',
            signature: '',
            products: ['coins'],
            isAutoRenewing: false,
            originalJson: '{}',
            isAcknowledged: true,
            purchaseState: PurchaseStateWrapper.purchased,
          )).single;
      setUp(() {
        online = false;
        iap.androidForTest = true;
        iap.pastPurchasesForTest = () async => [unacked()];
        iap.retryDelaysForTest = const [Duration(milliseconds: 20), Duration(milliseconds: 20)];
        serve((_) {
          if (!online) throw Exception('network');
          return {'status': 'granted', 'entitlements': ['pro']};
        });
      });
      tearDown(() {
        iap.reset(); // 타이머를 정리한다
        iap.androidForTest = null;
        iap.pastPurchasesForTest = null;
        iap.retryDelaysForTest = null;
      });

      test('제출이 실패하면 onResume에서 1분 제한 없이 다시 내고, 지급되면 멈춘다', () async {
        iap.retryDelaysForTest = const []; // 백오프 없이 onResume만 본다
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        expect((iap.unsentForTest, sent.length), (true, 1));
        iap.resumeForTest(); // 통신이 돌아오지 않았다: 다시 내 보지만 실패
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect((sent.length, iap.unsentForTest), (2, true));
        online = true;
        iap.resumeForTest();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect((sent.length, iap.unsentForTest), (3, false));
        expect(EntitlementStore.instance.has('pro'), isTrue);
        iap.resumeForTest(); // 낸 것이 없으면 제한 안의 일반 재제출이라 서버를 다시 부르지 않는다
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(sent.length, 3);
      });

      test('앞으로 오는 일이 없어도 백오프로 다시 내고, 다 쓰면 멈춘다', () async {
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        expect(sent.length, 1);
        online = true;
        await Future<void>.delayed(const Duration(milliseconds: 150));
        expect((sent.length, iap.unsentForTest), (2, false));
        // 계속 실패하면 정해진 횟수(2번)까지만
        online = false;
        iap.reset();
        sent.clear();
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        await Future<void>.delayed(const Duration(milliseconds: 300));
        expect((sent.length, iap.unsentForTest), (3, true));
      });

      test('구글이 "이미 가진 상품"으로 거절했는데 다시 낼 구매가 없으면(다른 계정에 연결된 구독) 까닭을 알린다. 다른 오류는 그대로', () async {
        online = true;
        iap.pastPurchasesForTest = () async => [acked()];
        PurchaseDetails failed(String message) => PurchaseDetails(
              productID: '',
              verificationData: PurchaseVerificationData(localVerificationData: '', serverVerificationData: '', source: 'google_play'),
              transactionDate: null,
              status: PurchaseStatus.error,
            )..error = IAPError(source: 'google_play', code: 'purchase_error', message: message);
        iap.busy = true;
        await iap.handleForTest(failed('BillingResponse.itemAlreadyOwned'));
        expect((iap.busy, iap.lastMessage), (false, IapKit.text('owned_elsewhere')));
        expect(sent, isEmpty, reason: '확인된 구매는 다시 내지 않는다');
        iap.busy = true;
        await iap.handleForTest(failed('BillingResponse.error'));
        expect(iap.lastMessage, IapKit.text('not_paid'));
        // 사던 것이 구독이면 옮길 수 있다. 팔기 전 확인도 같은 구매를 본다
        EntitlementStore.instance.apply({'products': [{'route': 'google', 'productId': 'coins', 'kind': 'subscription'}]}, save: false);
        expect(await iap.storeHasSubscription(), isTrue);
        iap.busy = true;
        iap.activeForTest = 'coins';
        await iap.handleForTest(failed('BillingResponse.itemAlreadyOwned'));
        expect((iap.lastMessage, iap.lastMovable), (IapKit.text('owned_elsewhere'), true));
      });

      test('제출 실패 뒤 스토어에는 이미 확인된 구매만 남음: 다시 내지 않고 /iap/me를 다시 읽어 권한이 반영된다', () async {
        iap.retryDelaysForTest = const []; // 백오프 없이 onResume만 본다
        var meReads = 0;
        var notified = 0;
        IapKit.configure(
          enabled: true,
          storage: IapKit.storage,
          api: (method, path, [body]) async {
            if (!online) throw Exception('network');
            if ('$method $path' == 'GET /iap/me') {
              meReads++;
              return {'entitlements': ['pro'], 'products': []};
            }
            sent.add(body);
            return {'status': 'granted', 'entitlements': ['pro']};
          },
        );
        EntitlementStore.instance.apply({'entitlements': <String>[], 'products': []}, save: false);
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        expect((iap.unsentForTest, sent.length), (true, 0));
        // 통신이 끊긴 동안 서버가 스토어 알림으로 먼저 확인·지급을 끝냈다: 스토어에는 확인된 구매만 남는다
        iap.pastPurchasesForTest = () async => [acked()];
        online = true;
        void onChange() => notified++;
        EntitlementStore.instance.addListener(onChange);
        addTearDown(() => EntitlementStore.instance.removeListener(onChange));
        iap.resumeForTest();
        await Future<void>.delayed(const Duration(milliseconds: 30));
        expect(sent, isEmpty, reason: '확인된 구매는 다시 내지 않는다');
        expect((iap.unsentForTest, meReads), (false, 1));
        expect(EntitlementStore.instance.has('pro'), isTrue);
        expect(notified, greaterThan(0), reason: '화면이 다시 그려지도록 알린다');
        iap.resumeForTest(); // 제출 실패가 없으니 일반 재제출(1분 제한 안)이라 다시 읽지 않는다
        await Future<void>.delayed(const Duration(milliseconds: 30));
        expect(meReads, 1);
      });

      test('로그아웃하면 다시 내지 않는다', () async {
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        iap.reset();
        sent.clear();
        online = true;
        await Future<void>.delayed(const Duration(milliseconds: 100));
        expect((sent.length, iap.unsentForTest), (0, false));
      });

      test('이미 내는 중이면 onResume이 겹쳐 내지 않는다', () async {
        iap.retryDelaysForTest = const [];
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        sent.clear();
        online = true;
        iap.resumeForTest();
        iap.resumeForTest();
        await Future<void>.delayed(const Duration(milliseconds: 30));
        expect(sent.length, 1);
      });

      test('iOS에서는 onResume이 아무것도 다시 내지 않는다', () async {
        iap.androidForTest = false;
        await iap.handleForTest(bought(PurchaseStatus.purchased, id: 'coins'));
        expect((iap.unsentForTest, sent.length), (false, 1));
        iap.resumeForTest();
        await Future<void>.delayed(const Duration(milliseconds: 100));
        expect(sent.length, 1);
      });
    });

    test('구매를 확인하는 사이 로그아웃하면 앞 계정의 결과를 새 계정에 넣지 않는다', () async {
      serve((_) {
        iap.reset(); // 서버가 답하기 전에 계정이 바뀌었다
        return {'status': 'granted', 'entitlements': ['pro']};
      });
      await iap.handleForTest(bought(PurchaseStatus.purchased));
      expect(EntitlementStore.instance.has('pro'), isFalse);
      expect((iap.lastResult, iap.lastMessage), (null, null));
    });
  });

  group('웹 결제', () {
    late List<(String, String, Object?)> calls;
    late Object? Function(String path, Map body) reply;
    final mem = <String, String>{};
    setUp(() async {
      calls = [];
      mem.clear();
      IapKit.configure(
        enabled: true,
        api: (m, p, [b]) async {
          calls.add((m, p, b));
          return reply(p, (b as Map?) ?? const {});
        },
        storage: IapStorage(get: (k) async => mem[k], set: (k, v) async => mem[k] = v, remove: (k) async => mem.remove(k)),
      );
    });

    test('돌아온 주소 읽기: 토스 성공 · 토스 실패 · Stripe · PortOne · 남의 주소', () {
      final ok = iapParseWebReturn(Uri.parse('app://pay/done?paymentKey=pk1&orderId=o_1&amount=4900&paymentType=NORMAL'))!;
      expect((ok.orderId, ok.providerKey, ok.amount, ok.failed), ('o_1', 'pk1', '4900', false));
      expect(ok.params, {'paymentType': 'NORMAL'});
      final fail = iapParseWebReturn(Uri.parse('app://pay/fail?code=PAY_PROCESS_CANCELED&message=x&orderId=o_1'))!;
      expect((fail.failed, fail.code), (true, 'PAY_PROCESS_CANCELED'));
      final st = iapParseWebReturn(Uri.parse('app://pay/done?o=o_2&s=cs_123'))!;
      expect((st.orderId, st.providerKey), ('o_2', 'cs_123'));
      final po = iapParseWebReturn(Uri.parse('app://pay/done?paymentId=o_3&txId=t'))!;
      expect((po.orderId, po.providerKey), ('o_3', ''));
      expect(iapParseWebReturn(Uri.parse('app://book/12')), isNull);
    });

    test('결제창 안에서 끝나는 공급자: 키를 저장했다가 돌아오면 확인하고, 지급되면 권한을 넣고 지운다', () async {
      reply = (p, b) => p == '/iap/web/checkout'
          ? {'orderId': 'o_9', 'amount': 1050, 'currency': 'USD', 'checkout': {'providerKey': 'cs_9', 'url': 'https://pay.example/cs_9'}}
          : {'status': 'granted', 'orderId': 'o_9', 'entitlements': ['plus']};
      final c = await IapWebPay.instance.checkout(route: 'stripe', productId: 'plus.year');
      expect((c.url.toString(), c.providerKey, c.amount), ('https://pay.example/cs_9', 'cs_9', 1050));
      expect(await IapWebPay.instance.openCount(), 1);
      final r = await IapWebPay.instance.handleReturn(Uri.parse('app://pay/done?o=o_9&s=cs_9'));
      expect(r!.status, IapWebStatus.granted);
      expect(EntitlementStore.instance.has('plus'), isTrue);
      expect(await IapWebPay.instance.openCount(), 0);
      expect(calls.last.$3, {'route': 'stripe', 'orderId': 'o_9', 'providerKey': 'cs_9'});
    });

    test('애플 외부 구매 토큰: 등록하고 받은 번호를 결제창에 넘긴다', () async {
      reply = (p, b) => p == '/iap/web/apple/tokens'
          ? {'externalPurchaseId': 'ext_1', 'tokenType': ''}
          : {'orderId': 'o_7', 'amount': 4900, 'currency': 'EUR', 'checkout': {'url': 'https://pay.example/o_7'}};
      final id = await IapWebPay.instance.sendAppleExternalToken('eyJ0b2tlbiI6MX0');
      expect(id, 'ext_1');
      expect(calls[0].$2, '/iap/web/apple/tokens');
      expect(calls[0].$3, {'token': 'eyJ0b2tlbiI6MX0'});
      await IapWebPay.instance.checkout(route: 'stripe', productId: 'plus.year', target: '', externalPurchaseId: id);
      expect(calls[1].$3, {'route': 'stripe', 'productId': 'plus.year', 'externalPurchaseId': 'ext_1'});
      await IapWebPay.instance.checkout(route: 'stripe', productId: 'plus.year', target: '', googleExternalToken: 'gtok');
      expect(calls[2].$3, {'route': 'stripe', 'productId': 'plus.year', 'googleExternalToken': 'gtok'});
    });

    test('결과 모름 · 통신 실패는 남겨 두고 resume이 다시 낸다. 실패는 지운다', () async {
      var answer = 0;
      reply = (p, b) {
        if (answer == 0) return {'status': 'pending', 'orderId': 'o_5'};
        if (answer == 1) throw Exception('offline');
        return {'status': 'already', 'orderId': 'o_5', 'entitlements': ['plus']};
      };
      final r = await IapWebPay.instance.handleReturn(Uri.parse('app://pay/done?paymentKey=pk5&orderId=o_5&amount=4900'), route: 'toss');
      expect(r!.status, IapWebStatus.pending);
      answer = 1;
      expect(await IapWebPay.instance.resume(), isEmpty);
      expect(await IapWebPay.instance.openCount(), 1);
      answer = 2;
      final done = await IapWebPay.instance.resume();
      expect(done.single.status, IapWebStatus.already);
      expect(calls.last.$3, {'route': 'toss', 'orderId': 'o_5', 'providerKey': 'pk5', 'amount': '4900'});
      expect(await IapWebPay.instance.openCount(), 0);

      reply = (p, b) => throw const IapApiError(402, 'iap_payment_failed', '');
      final f = await IapWebPay.instance.handleReturn(Uri.parse('app://pay/done?paymentKey=pk6&orderId=o_6&amount=4900'), route: 'toss');
      expect((f!.status, f.message), (IapWebStatus.failed, IapKit.text('not_paid')));
      expect(await IapWebPay.instance.openCount(), 0);
    });

    test('취소로 돌아오면 서버에 내지 않는다. 이미 가진 권한은 두 번 사지 않게 안내한다', () async {
      reply = (p, b) => throw StateError('부르면 안 됨');
      final r = await IapWebPay.instance.handleReturn(Uri.parse('app://pay/fail?code=USER_CANCEL&orderId=o_7'), route: 'toss');
      expect(r!.status, IapWebStatus.failed);
      expect(calls, isEmpty);
      final e = const IapApiError(409, 'iap_already_entitled', '');
      expect((iapWebStatusOf(e), iapWebErrorText(e)), (IapWebStatus.rejected, IapKit.text('already_entitled')));
      expect(iapWebStatusOf(const IapApiError(409, 'iap_payment_in_progress', '')), IapWebStatus.retryLater);
    });

    test('정기 결제: 등록 창 값을 받고, 돌아오면 카드 등록과 첫 결제를 낸다', () async {
      reply = (p, b) => switch (p) {
            '/iap/web/billing/start' => {
                'customerRef': 'ck_abcdefghijklmnopqrstuv',
                'params': {'customerKey': 'ck_abcdefghijklmnopqrstuv', 'method': 'CARD'},
                'productId': 'plus.month',
                'planId': '',
                'period': 'month',
                'amount': 9900,
                'currency': 'KRW'
              },
            _ => {'status': 'granted', 'orderId': 'b_1', 'entitlements': ['plus']},
          };
      final s = await IapWebBilling.instance.start(route: 'toss', productId: 'plus.month', termsVersion: '2026-12');
      expect((s.customerRef, s.params['method'], s.period, s.amount), ('ck_abcdefghijklmnopqrstuv', 'CARD', 'month', 9900));
      // 남이 연 등록(다른 customerKey)이나 상관없는 주소는 받지 않는다
      expect(await IapWebBilling.instance.handleReturn(Uri.parse('app://bill/ok?customerKey=ck_other_xxxxxxxxxxxxxxxxx&authKey=a')), isNull);
      expect(await IapWebBilling.instance.handleReturn(Uri.parse('app://book/1')), isNull);
      final r = await IapWebBilling.instance.handleReturn(Uri.parse('app://bill/ok?customerKey=ck_abcdefghijklmnopqrstuv&authKey=auth_1'));
      expect(r!.status, IapWebStatus.granted);
      expect(EntitlementStore.instance.has('plus'), isTrue);
      expect(calls.last.$3, {
        'route': 'toss',
        'productId': 'plus.month',
        'customerRef': 'ck_abcdefghijklmnopqrstuv',
        'params': {'authKey': 'auth_1', 'customerKey': 'ck_abcdefghijklmnopqrstuv'},
        'termsVersion': '2026-12',
      });
      // 한 번 처리한 등록은 다시 받지 않는다
      expect(await IapWebBilling.instance.handleReturn(Uri.parse('app://bill/ok?customerKey=ck_abcdefghijklmnopqrstuv&authKey=auth_1')), isNull);
    });

    test('정기 결제: 등록을 취소하면 서버에 내지 않고, 첫 결제 거절은 실패다', () async {
      reply = (p, b) => p == '/iap/web/billing/start'
          ? {'customerRef': 'ck_abcdefghijklmnopqrstuv', 'params': <String, String>{}}
          : throw const IapApiError(402, 'iap_payment_failed', '');
      await IapWebBilling.instance.start(route: 'toss', productId: 'plus.month', termsVersion: '1');
      final n = calls.length;
      final c = await IapWebBilling.instance.handleReturn(Uri.parse('app://bill/fail?code=USER_CANCEL&message=x'));
      expect((c!.status, calls.length), (IapWebStatus.failed, n));
      await IapWebBilling.instance.start(route: 'toss', productId: 'plus.month', termsVersion: '1');
      final f = await IapWebBilling.instance.handleReturn(Uri.parse('app://bill/ok?customerKey=ck_abcdefghijklmnopqrstuv&authKey=a'));
      expect((f!.status, f.message), (IapWebStatus.failed, IapKit.text('not_paid')));
    });

    test('정기 결제: 카드 · 구독 목록, 해지 · 해지 취소 · 카드 삭제', () async {
      reply = (p, b) => switch (p) {
            '/iap/web/billing' => {
                'cards': [
                  {'id': 7, 'route': 'toss', 'cardLast4': '1234', 'cardIssuer': '61', 'inUse': true, 'createdAt': '2026-12-19T01:00:00Z'}
                ],
                'subscriptions': [
                  {'route': 'toss', 'originalId': 'ws_1', 'productId': 'plus.month', 'state': 'paid', 'expiresAt': '2027-01-19T01:00:00Z',
                    'graceUntil': null, 'autoRenew': true, 'nextChargeAt': '2027-01-18T01:00:00Z', 'cardId': 7}
                ],
              },
            '/iap/web/billing/cancel' => {'originalId': 'ws_1', 'autoRenew': false, 'expiresAt': '2027-01-19T01:00:00Z'},
            _ => null,
          };
      final l = await IapWebBilling.instance.list();
      expect((l.cards.single.id, l.cards.single.last4, l.cards.single.inUse), (7, '1234', true));
      final sub = l.subscriptions.single;
      expect((sub.originalId, sub.autoRenew, sub.inGrace, sub.cardId), ('ws_1', true, false, 7));
      expect(await IapWebBilling.instance.cancel('ws_1'), DateTime.utc(2027, 1, 19, 1));
      expect(calls.last.$3, {'originalId': 'ws_1'});
      await IapWebBilling.instance.deleteCard(7);
      expect((calls.last.$1, calls.last.$2), ('DELETE', '/iap/web/billing/cards/7'));
      final w = await IapWebBilling.instance.subscribeWithCard(route: 'toss', productId: 'plus.month', cardId: 7, termsVersion: '1');
      expect(w.status, IapWebStatus.pending); // 202(본문 없음): 결과를 아직 모른다
      expect(calls.last.$3, {'route': 'toss', 'productId': 'plus.month', 'billingKeyId': 7, 'termsVersion': '1'});
    });
  });

  group('결제 경로 훅', () {
    setUp(() {
      EntitlementStore.instance.apply({
        'routes': ['apple', 'google'],
        'web': [
          {'route': 'stripe', 'productId': 'plus.year', 'currency': 'EUR', 'amount': 4999},
          {'route': 'toss', 'productId': 'plus.year', 'currency': 'KRW', 'amount': 49000},
        ],
      }, save: false);
      IapPayments.instance.storefront = () async => 'deu';
    });
    tearDown(() {
      IapPayments.instance.chooser = null;
      debugDefaultTargetPlatformOverride = null;
    });

    test('판단 함수가 없으면 늘 앱 안 결제', () async {
      expect((await IapPayments.instance.choose('plus.year')).isStore, isTrue);
    });

    test('판단 함수에 플랫폼 · 나라 · 웹 금액을 넘기고, 고른 PG의 금액을 붙여 돌려준다', () async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      IapPaymentContext? seen;
      IapPayments.instance.chooser = (c) {
        seen = c;
        return c.storefront == 'DEU' ? const IapPaymentChoice.appleExternal('stripe') : const IapPaymentChoice.store();
      };
      final got = await IapPayments.instance.choose('plus.year');
      expect((seen!.platform, seen!.storefront, seen!.webOffers.length), ('ios', 'DEU', 2));
      expect((got.path, got.route, got.offer!.amount, got.offer!.currency), (IapPaymentPath.appleExternal, 'stripe', 4999, 'EUR'));
    });

    test('고를 수 없는 답은 앱 안 결제로 돌린다', () async {
      debugDefaultTargetPlatformOverride = TargetPlatform.android;
      IapPayments.instance.chooser = (c) => const IapPaymentChoice.appleExternal('stripe'); // Android에서 애플 외부 구매
      expect((await IapPayments.instance.choose('plus.year')).isStore, isTrue);
      IapPayments.instance.chooser = (c) => const IapPaymentChoice.googleExternal('paypal'); // 웹으로 팔지 않는 PG
      expect((await IapPayments.instance.choose('plus.year')).isStore, isTrue);
      IapPayments.instance.chooser = (c) => const IapPaymentChoice.web('toss');
      expect((await IapPayments.instance.choose('other.item')).isStore, isTrue); // 웹으로 팔지 않는 상품
      final ok = await IapPayments.instance.choose('plus.year');
      expect((ok.path, ok.offer!.amount), (IapPaymentPath.web, 49000));
    });

    test('스토어 나라를 못 읽어도 묻는다. /iap/me에 web이 없으면 웹 금액을 비운다', () async {
      IapPayments.instance.storefront = () async => throw Exception('offline');
      String? country;
      IapPayments.instance.chooser = (c) {
        country = c.storefront;
        return const IapPaymentChoice.store();
      };
      await IapPayments.instance.choose('plus.year');
      expect(country, '');
      EntitlementStore.instance.apply({'routes': ['apple']}, save: false);
      expect(EntitlementStore.instance.webOffers, isEmpty);
    });
  });
}
