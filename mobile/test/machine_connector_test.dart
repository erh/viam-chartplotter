import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
// Only for its method-channel implementation, to fake a failing keychain.
// ignore: depend_on_referenced_packages
import 'package:flutter_secure_storage_platform_interface/flutter_secure_storage_platform_interface.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:viam_chartplotter_mobile/auth/machine_keys.dart';
import 'package:viam_chartplotter_mobile/auth/viam_session.dart';
import 'package:viam_chartplotter_mobile/connect.dart';
import 'package:viam_sdk/protos/app/app.dart';
// AppClient isn't exported by the SDK's public library.
// ignore: implementation_imports
import 'package:viam_sdk/src/app/app.dart';
import 'package:viam_sdk/viam_sdk.dart';

// The rule this guards: only an owner may create a machine API key, so an
// operator must still be able to connect, with their own access token.

class _FakeRobot extends Fake implements RobotClient {}

class _FakeApp extends Fake implements AppClient {
  _FakeApp(this.createKeyError);
  final Object? createKeyError;
  Object? deleteKeyError;
  final created = <String>[];
  final deleted = <String>[];

  @override
  Future<CreateKeyResponse> createKey(
      List<ViamAuthorization> authorizations, String name) async {
    if (createKeyError != null) throw createKeyError!;
    created.add(name);
    return CreateKeyResponse(id: 'key-id', key: 'key-secret');
  }

  @override
  Future<void> deleteKey(String id) async {
    if (deleteKeyError != null) throw deleteKeyError!;
    deleted.add(id);
  }
}

class _FakeViam extends Fake implements Viam {
  _FakeViam(this.appClient);
  @override
  final _FakeApp appClient;
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  final denied = Exception('gRPC Error (code: 7, codeName: PERMISSION_DENIED, '
      'message: user is not authorized to create api key: errPermissionDenied)');

  late List<DialOptions> dials;
  Future<RobotClient> dialer(String fqdn, RobotClientOptions options) async {
    dials.add(options.dialOptions);
    return _FakeRobot();
  }

  setUp(() {
    dials = [];
    FlutterSecureStorage.setMockInitialValues({});
  });

  Future<void> connect(_FakeApp app, String robotId, {String? token}) =>
      MachineConnector(viam: _FakeViam(app), accessToken: token, dialer: dialer)
          .connect(robotId, 'org', cachedFqdn: 'boat.viam.cloud');

  test('an operator refused a key dials with their access token', () async {
    final app = _FakeApp(denied);
    await connect(app, 'operator-boat', token: 'tok');
    expect(dials.single.accessToken, 'tok');
    expect(dials.single.credentials, isNull);
    expect(dials.single.attemptMdns, isFalse);
  });

  test('an owner still dials with a machine key', () async {
    await connect(_FakeApp(null), 'owner-boat', token: 'tok');
    expect(dials.single.accessToken, isNull);
    expect(dials.single.authEntity, 'key-id');
    expect(dials.single.credentials?.payload, 'key-secret');
  });

  test('other key-creation failures are surfaced, not worked around', () async {
    final app = _FakeApp(Exception('UNAVAILABLE: connection reset'));
    await expectLater(
        connect(app, 'offline-boat', token: 'tok'), throwsException);
    expect(dials, isEmpty);
  });

  test('without a token the refusal is surfaced', () async {
    await expectLater(connect(_FakeApp(denied), 'no-token-boat'),
        throwsA(same(denied)));
    expect(dials, isEmpty);
  });

  group('keys left behind on app.viam.com', () {
    const channel =
        MethodChannel('plugins.it_nomads.com/flutter_secure_storage');
    final messenger =
        TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

    String saved(String id) => jsonEncode({'id': id, 'key': 'secret-$id'});

    MachineConnector connector(_FakeApp app, {String? token}) =>
        MachineConnector(
            viam: _FakeViam(app),
            accessToken: token,
            dialer: (fqdn, options) async {
              dials.add(options.dialOptions);
              if (options.dialOptions.authEntity == 'revoked') {
                throw Exception('UNAUTHENTICATED: invalid key');
              }
              return _FakeRobot();
            });

    test('an unreadable keychain never mints a second key', () async {
      final previous = FlutterSecureStoragePlatform.instance;
      FlutterSecureStoragePlatform.instance = MethodChannelFlutterSecureStorage();
      addTearDown(() => FlutterSecureStoragePlatform.instance = previous);
      messenger.setMockMethodCallHandler(
          channel, (_) async => throw PlatformException(code: 'locked'));
      addTearDown(() => messenger.setMockMethodCallHandler(channel, null));

      final app = _FakeApp(null);
      await connector(app, token: 'tok')
          .connect('locked-boat', 'org', cachedFqdn: 'f');
      expect(dials.single.accessToken, 'tok');
      await expectLater(
          connector(app).connect('locked-boat', 'org', cachedFqdn: 'f'),
          throwsException);
      expect(app.created, isEmpty);
    });

    test('a saved key is reused', () async {
      FlutterSecureStorage.setMockInitialValues(
          {'machine_api_key_boat': saved('good')});
      final app = _FakeApp(null);
      await connector(app).connect('boat', 'org', cachedFqdn: 'f');
      expect(dials.single.authEntity, 'good');
      expect(app.created, isEmpty);
    });

    test('a rejected key is deleted when it is replaced', () async {
      FlutterSecureStorage.setMockInitialValues(
          {'machine_api_key_boat': saved('revoked')});
      final app = _FakeApp(null);
      final c = connector(app);
      await c.connect('boat', 'org', cachedFqdn: 'f');
      await c.cleanup;
      expect(dials.last.authEntity, 'key-id');
      expect(app.deleted, ['revoked']);
    });

    test('a delete that fails is retried on the next connect', () async {
      FlutterSecureStorage.setMockInitialValues(
          {'machine_api_key_boat': saved('revoked')});
      final app = _FakeApp(null)..deleteKeyError = Exception('UNAVAILABLE');
      var c = connector(app);
      await c.connect('boat', 'org', cachedFqdn: 'f');
      await c.cleanup;
      expect(app.deleted, isEmpty);

      app.deleteKeyError = null;
      c = connector(app);
      await c.connect('boat', 'org', cachedFqdn: 'f');
      await c.cleanup;
      expect(app.deleted, ['revoked']);
      expect(app.created, hasLength(1));
    });

    test('two connects at once share one new key', () async {
      final app = _FakeApp(null);
      await Future.wait([
        connector(app).connect('boat', 'org', cachedFqdn: 'f'),
        connector(app).connect('boat', 'org', cachedFqdn: 'f'),
      ]);
      expect(app.created, hasLength(1));
    });

    test('signing out deletes every saved key and nothing else', () async {
      FlutterSecureStorage.setMockInitialValues({
        'machine_api_key_a': saved('a'),
        'machine_api_key_b': saved('b'),
        'last_machine': '{}',
      });
      final app = _FakeApp(null);
      final session = ViamSession()..viam = _FakeViam(app);
      await session.signOut();
      expect(app.deleted, unorderedEquals(['a', 'b']));
      expect(await const FlutterSecureStorage().readAll(),
          {'last_machine': '{}'});
      expect(session.viam, isNull);
    });

    test('the key name says which device and when', () {
      expect(MachineKeys.keyName('iPhone 15 Pro', DateTime(2026, 12, 31)),
          'chartplotter-mobile (iPhone 15 Pro, 2026-12-31)');
    });
  });
}
