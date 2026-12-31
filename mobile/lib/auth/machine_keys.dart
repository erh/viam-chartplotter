import 'dart:async';
import 'dart:convert';

import 'package:device_info_plus/device_info_plus.dart';
import 'package:flutter/foundation.dart';
import 'package:viam_sdk/viam_sdk.dart';

import 'token_store.dart';

typedef MachineKey = ({String id, String key});

/// The machine API keys this install has created on app.viam.com.
///
/// Each is a robot-owner credential that outlives the user's session, so every
/// key has to be either in use here or deleted there. A key we stop using goes
/// on a durable "to delete" list first and leaves it only once Viam confirms,
/// so being offline at the wrong moment delays the delete instead of losing it.
class MachineKeys {
  final TokenStore _store = TokenStore();

  static const _prefix = 'machine_api_key_';
  static const _kPending = 'machine_keys_to_delete';

  /// The saved key for [robotId], or null when there really is none. Throws
  /// [StorageUnreadable] when the keychain can't say.
  Future<MachineKey?> load(String robotId) async =>
      _decode(await _store.readStrict(key: '$_prefix$robotId'));

  static final Map<String, Future<MachineKey>> _minting = {};

  /// Create and save a key for [robotId]. Concurrent calls for one machine
  /// share a single key.
  Future<MachineKey> mint(Viam viam, String robotId, String orgId) =>
      _minting[robotId] ??= _mint(viam, robotId, orgId)
          .whenComplete(() {
        // Block body: returning the removed future would await itself.
        _minting.remove(robotId);
      });

  Future<MachineKey> _mint(Viam viam, String robotId, String orgId) async {
    final resp = await viam.appClient.createKey(
      [
        ViamAuthorization(
          authorizationId: AuthorizationId.robotOwner,
          resourceType: ResourceType.robot,
          resourceId: robotId,
          organizationId: orgId,
          identityType: IdentityType.apiKey,
        ),
      ],
      keyName(await _deviceModel(), DateTime.now()),
    );
    try {
      await _store.write(
        key: '$_prefix$robotId',
        value: jsonEncode({'id': resp.id, 'key': resp.key}),
      );
    } catch (_) {
      // Storage unavailable — the key still works for this run.
    }
    return (id: resp.id, key: resp.key);
  }

  /// Stop using [robotId]'s saved key and queue it for deletion.
  Future<void> retire(String robotId) =>
      _retireEntries(['$_prefix$robotId']);

  /// Stop using every saved key and queue them all for deletion.
  Future<void> retireAll() async =>
      _retireEntries(await _store.keysWithPrefix(_prefix));

  Future<void> _retireEntries(Iterable<String> entries) => _locked(() async {
        final pending = await _pending();
        final readable = <String>[];
        for (final entry in entries) {
          try {
            final k = _decode(await _store.readStrict(key: entry));
            if (k != null) pending.add(k.id);
            readable.add(entry);
          } on StorageUnreadable {
            // Leave it in place: dropping it would lose the only record of
            // the key's id.
          }
        }
        await _savePending(pending);
        for (final entry in readable) {
          await _store.delete(key: entry);
        }
      });

  /// Delete queued keys from app.viam.com. Never throws; whatever fails stays
  /// queued for the next call.
  Future<void> deleteRetired(Viam viam) async {
    try {
      for (final id in await _pending()) {
        try {
          await viam.appClient.deleteKey(id).timeout(_deleteTimeout);
        } catch (e) {
          if (!_isNotFound(e)) continue;
        }
        await _locked(
            () async => _savePending((await _pending())..remove(id)));
      }
    } catch (_) {
      // The list itself is unreadable right now; it is still on disk.
    }
  }

  static const _deleteTimeout = Duration(seconds: 5);

  static bool _isNotFound(Object e) {
    final s = e.toString().toLowerCase();
    return s.contains('not_found') || s.contains('not found');
  }

  Future<Set<String>> _pending() async {
    final raw = await _store.readStrict(key: _kPending);
    if (raw == null) return {};
    try {
      return (jsonDecode(raw) as List).cast<String>().toSet();
    } catch (_) {
      return {};
    }
  }

  Future<void> _savePending(Set<String> ids) => ids.isEmpty
      ? _store.delete(key: _kPending)
      : _store.write(key: _kPending, value: jsonEncode(ids.toList()));

  static Future<void> _lock = Future.value();

  /// Serializes read-modify-write of the pending list.
  static Future<void> _locked(Future<void> Function() body) {
    final run = _lock.then((_) => body());
    _lock = run.catchError((_) {});
    return run;
  }

  static MachineKey? _decode(String? raw) {
    if (raw == null) return null;
    try {
      final m = jsonDecode(raw) as Map<String, dynamic>;
      final id = m['id'];
      final key = m['key'];
      if (id is String && key is String) return (id: id, key: key);
    } catch (_) {
      // Corrupt entry — treat as no stored key.
    }
    return null;
  }

  /// What the key is called on app.viam.com: enough to tell whose device it
  /// is and how old, so a stale one can be recognized there.
  @visibleForTesting
  static String keyName(String device, DateTime created) =>
      'chartplotter-mobile ($device, '
      '${created.toIso8601String().substring(0, 10)})';

  static Future<String> _deviceModel() async {
    try {
      final info = DeviceInfoPlugin();
      switch (defaultTargetPlatform) {
        case TargetPlatform.iOS:
          return (await info.iosInfo).modelName;
        case TargetPlatform.android:
          final a = await info.androidInfo;
          return '${a.manufacturer} ${a.model}';
        case TargetPlatform.macOS:
          return (await info.macOsInfo).model;
        default:
      }
    } catch (_) {}
    return defaultTargetPlatform.name;
  }
}
