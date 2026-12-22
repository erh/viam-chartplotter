import 'package:flutter/material.dart';

import '../boat_state.dart';
import 'anchor_alarm.dart';

/// Anchor alarm sheet: drop the anchor at the boat, set the radius, turn the
/// alarm off. Placing the anchor on the chart needs the chart, so that button
/// pops with the radius in feet and the caller arms a tap.
///
/// The alarm itself runs on the boat (anchor_alarm.go), so it keeps watching
/// with the app closed.
class AnchorSheet extends StatefulWidget {
  const AnchorSheet({super.key, required this.state, required this.send});

  final BoatState state;

  /// Sends one DoCommand to the sensor; throws if the boat refuses it.
  final Future<void> Function(Map<String, dynamic> cmd) send;

  @override
  State<AnchorSheet> createState() => _AnchorSheetState();
}

class _AnchorSheetState extends State<AnchorSheet> {
  static const _minFt = 20, _maxFt = 6500;

  late final TextEditingController _radius = TextEditingController(
      text: '${_savedRadiusFt(widget.state.anchor) ?? 150}');
  bool _busy = false;
  String? _error;

  static int? _savedRadiusFt(AnchorStatus? s) {
    final r = s?.radiusM;
    return r == null ? null : metresToFeet(r);
  }

  /// The typed radius, or null while it isn't one the sensor accepts.
  int? get _radiusFt {
    final ft = int.tryParse(_radius.text.trim());
    return ft != null && ft >= _minFt && ft <= _maxFt ? ft : null;
  }

  @override
  void dispose() {
    _radius.dispose();
    super.dispose();
  }

  Future<void> _run(Map<String, dynamic> cmd) async {
    setState(() {
      _busy = true;
      _error = null;
    });
    String? error;
    try {
      await widget.send(cmd);
    } catch (e) {
      error = '$e';
    }
    if (!mounted) return;
    setState(() {
      _busy = false;
      _error = error;
    });
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.state,
      builder: (context, _) {
        final s = widget.state.anchor;
        final set = s?.anchor != null;
        final ft = _radiusFt;
        final ready = s != null && !_busy && ft != null;
        final d = s?.distanceM;
        return SafeArea(
          child: SingleChildScrollView(
            padding: EdgeInsets.fromLTRB(
                20, 0, 20, 20 + MediaQuery.viewInsetsOf(context).bottom),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text('Anchor alarm',
                    style: Theme.of(context).textTheme.titleLarge),
                const SizedBox(height: 8),
                Text(
                  switch (s) {
                    null => "Can't read the anchor alarm.",
                    _ when !set => 'Not set.',
                    _ when s.reason == 'no_gps' => 'No GPS position',
                    _ when s.alarm => 'Dragging: outside the circle',
                    _ => 'Watching',
                  },
                  style: TextStyle(
                    fontSize: 16,
                    fontWeight: FontWeight.w600,
                    color: s?.alarm == true
                        ? Colors.redAccent
                        : set
                            ? Colors.green
                            : null,
                  ),
                ),
                if (set && d != null)
                  Text('${metresToFeet(d)} ft from anchor '
                      '(furthest ${metresToFeet(s!.maxDistanceM ?? d)} ft)'),
                const SizedBox(height: 12),
                Row(
                  children: [
                    SizedBox(
                      width: 150,
                      child: TextField(
                        controller: _radius,
                        keyboardType: TextInputType.number,
                        decoration: InputDecoration(
                          labelText: 'Radius',
                          suffixText: 'ft',
                          errorText: ft == null ? '$_minFt to $_maxFt' : null,
                        ),
                        onChanged: (_) => setState(() {}),
                      ),
                    ),
                    const SizedBox(width: 12),
                    if (set && ft != _savedRadiusFt(s))
                      FilledButton(
                        onPressed: ready
                            ? () => _run({'set_radius': feetToMetres(ft)})
                            : null,
                        child: const Text('Save'),
                      ),
                  ],
                ),
                const SizedBox(height: 16),
                Wrap(
                  spacing: 8,
                  children: [
                    if (!set)
                      FilledButton(
                        onPressed: ready
                            ? () => _run({
                                  'set_anchor': {'radius_m': feetToMetres(ft)}
                                })
                            : null,
                        child: const Text('Anchor is here'),
                      ),
                    OutlinedButton(
                      onPressed: ready ? () => Navigator.pop(context, ft) : null,
                      child: Text(set ? 'Move anchor' : 'Pick on chart'),
                    ),
                    if (set)
                      OutlinedButton(
                        onPressed:
                            _busy ? null : () => _run({'clear_anchor': true}),
                        child: const Text('Turn off'),
                      ),
                  ],
                ),
                if (_error case final e?)
                  Padding(
                    padding: const EdgeInsets.only(top: 8),
                    child:
                        Text(e, style: const TextStyle(color: Colors.redAccent)),
                  ),
              ],
            ),
          ),
        );
      },
    );
  }
}
