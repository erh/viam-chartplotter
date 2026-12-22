import 'package:flutter/material.dart';

import 'anchor_alarm.dart';

/// Pill under the SOG/COG readout while the anchor alarm is set: how far the
/// boat is from the anchor, red with the reason once the alarm is on. Tapping
/// it opens the anchor sheet.
class AnchorChip extends StatelessWidget {
  const AnchorChip({super.key, required this.status, required this.onTap});
  final AnchorStatus status;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final d = status.distanceM;
    return Material(
      color:
          status.alarm ? Colors.red.shade700 : Colors.black.withValues(alpha: 0.6),
      borderRadius: BorderRadius.circular(20),
      child: InkWell(
        borderRadius: BorderRadius.circular(20),
        onTap: onTap,
        child: Container(
          constraints: const BoxConstraints(maxWidth: 230),
          padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 8),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              const Icon(Icons.anchor, size: 16, color: Colors.white),
              const SizedBox(width: 6),
              Flexible(
                child: Text(
                  status.alarm
                      ? anchorAlarmText(status)
                      : d == null
                          ? 'Waiting for GPS'
                          : '${metresToFeet(d)} of '
                              '${metresToFeet(status.radiusM ?? 0)} ft',
                  style: const TextStyle(
                      color: Colors.white,
                      fontSize: 14,
                      fontWeight: FontWeight.w600),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
