import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:viam_sdk/viam_sdk.dart';

import 'auth/machine_keys.dart';
import 'auth/token_store.dart';

/// Storage key for the last-connected machine (`{robotId, orgId, name, fqdn}`),
/// written by the machine picker and read for launch auto-connect and for
/// re-dialing after the connection dies (e.g. phone lock). `fqdn` is the
/// resolved main-part address, cached so a re-dial can skip the app.viam.com
/// lookup; records written by older builds don't have it.
const kLastMachineKey = 'last_machine';

/// Dials a machine's main part via app.viam.com signaling with a per-machine
/// robot-owner API key — minted through the app API on first use, saved by
/// [MachineKeys], replaced (and the old one deleted) if it stops working, one
/// retry on a dial timeout. Machine API keys are preferred: dials with our OAuth
/// app's access token have been seen to hang, and robot secrets are
/// deprecated (empty/disabled on newer machines).
///
/// Only an owner may create a key, though. For an operator app.viam.com
/// refuses with PERMISSION_DENIED, so those users dial with their own
/// [accessToken] instead, which carries exactly the access they were granted.
///
/// No local/mDNS attempt: viam-server's `_rpc._tcp` advertisement is its
/// internal signaling listener bound to the MACHINE'S OWN loopback (a
/// 127.0.0.1 A-record and an ephemeral port), usable only by clients on the
/// boat itself — and the Dart SDK both dials it from off-box and mutates its
/// dial options on the mDNS attempt so its own fallback redials the same
/// dead endpoint. Cloud signaling is only the handshake — ICE still picks a
/// direct LAN path when both peers are on the boat network.
class MachineConnector {
  MachineConnector({
    required this.viam,
    this.accessToken,
    @visibleForTesting this.dialer = RobotClient.atAddress,
  });

  final Viam viam;

  /// The signed-in user's token, current as of this connect attempt. Used only
  /// when the user isn't allowed to create a machine key.
  final String? accessToken;

  final Future<RobotClient> Function(String fqdn, RobotClientOptions options)
      dialer;

  final MachineKeys _keys = MachineKeys();

  /// Deletion of keys this install no longer uses. Runs beside the dial so a
  /// slow or failing delete never holds up connecting.
  @visibleForTesting
  Future<void> cleanup = Future.value();

  /// The main-part address this connector resolved (or was handed). Callers
  /// persist it alongside the machine so the next dial can skip the lookup.
  String? fqdn;

  /// Dial [robotId]. [cachedFqdn] skips the app.viam.com part lookup — worth
  /// doing on every re-dial, because two cloud round trips ahead of the
  /// handshake are the part most likely to fail on the marginal link that
  /// caused the reconnect in the first place.
  Future<RobotClient> connect(
    String robotId,
    String orgId, {
    String? cachedFqdn,
  }) async {
    var address = cachedFqdn ?? await _lookupFqdn(robotId);
    fqdn = address;
    final MachineKey? stored;
    try {
      stored = await _keys.load(robotId);
    } on StorageUnreadable {
      // There may well be a good key we can't see right now. Minting here
      // would overwrite it and leave it orphaned on app.viam.com.
      final token = accessToken;
      if (token == null) rethrow;
      return await _dialWithToken(address, token);
    }
    cleanup = _keys.deleteRetired(viam);
    if (stored != null) {
      try {
        return await _dialWithKey(address, stored);
      } catch (e) {
        if (!_isAuthFailure(e)) {
          // The credential is fine, the link is not — or a cached address has
          // gone stale. Re-resolve if we were dialing a cached address, then
          // retry once with the same key. Minting a replacement we don't need
          // costs a cloud round trip on every flaky-link retry and litters the
          // org with single-use keys.
          if (cachedFqdn != null) {
            address = await _lookupFqdn(robotId);
            fqdn = address;
          }
          return await _dialWithKey(address, stored);
        }
        // Key revoked/rotated server-side — discard and mint a fresh one.
        await _keys.retire(robotId);
        cleanup = _keys.deleteRetired(viam);
      }
    }
    final token = accessToken;
    final MachineKey minted;
    try {
      minted = await _keys.mint(viam, robotId, orgId);
    } catch (e) {
      if (token == null || !_isPermissionDenied(e)) rethrow;
      try {
        return await _dialWithToken(address, token);
      } catch (e) {
        throw Exception("couldn't reach the boat with your Viam sign-in. "
            "It may be offline. If it's online, ask its owner to make you an "
            'owner of this machine. ($e)');
      }
    }
    try {
      return await _dialWithKey(address, minted);
    } on TimeoutException {
      // Signaling/answerer hiccups showed up as one-off 10 s dial timeouts
      // during testing while the identical dial succeeded moments later —
      // one retry before surfacing the error.
      return await _dialWithKey(address, minted);
    }
  }

  Future<String> _lookupFqdn(String robotId) async {
    final parts = await viam.appClient.listRobotParts(robotId);
    return parts.firstWhere((p) => p.mainPart).fqdn;
  }

  /// Whether a failed dial means the credential was rejected, as opposed to a
  /// network/timeout blip. Only the former should discard the cached key.
  static bool _isAuthFailure(Object e) {
    if (e is TimeoutException) return false;
    final s = e.toString().toLowerCase();
    return s.contains('unauthenticated') ||
        s.contains('permission denied') ||
        s.contains('permission_denied') ||
        s.contains('unauthorized');
  }

  /// Whether app.viam.com knows who we are but won't let us do this.
  static bool _isPermissionDenied(Object e) {
    final s = e.toString().toLowerCase();
    return s.contains('permission_denied') || s.contains('permission denied');
  }

  Future<RobotClient> _dialWithKey(String fqdn, MachineKey k) =>
      _dial(fqdn, RobotClientOptions.withApiKey(k.id, k.key));

  Future<RobotClient> _dialWithToken(String fqdn, String token) => _dial(
        fqdn,
        RobotClientOptions.withDialOptions(DialOptions()..accessToken = token),
      );

  Future<RobotClient> _dial(String fqdn, RobotClientOptions options) {
    options
      ..dialOptions.attemptMdns = false
      // The SDK default is 3 attempts × 10 s, and a timed-out attempt
      // throws away ALL signaling/ICE progress and restarts the handshake
      // from scratch. A remote boat on cellular routinely needs >10 s for
      // the TURN negotiation, so the default either never completes an
      // attempt or burns 20 s of restarts first. One uninterrupted 25 s
      // window connects in the time the negotiation actually takes; the
      // retry policy lives in [connect], which understands auth vs link
      // failures — not in a blind attempt loop.
      ..dialOptions.initialConnectionAttempts = 1
      ..dialOptions.initialConnectionAttemptTimeout =
          const Duration(seconds: 25)
      ..dialOptions.timeout = const Duration(seconds: 25);
    return dialer(fqdn, options);
  }
}
