import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:flutter_test/flutter_test.dart';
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

  @override
  Future<CreateKeyResponse> createKey(
      List<ViamAuthorization> authorizations, String name) async {
    if (createKeyError != null) throw createKeyError!;
    return CreateKeyResponse(id: 'key-id', key: 'key-secret');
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
}
