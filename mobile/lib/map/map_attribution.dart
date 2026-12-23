import 'package:flutter/material.dart';

import '../tile_sources.dart';

/// Credit line for the map data on screen. OpenStreetMap and Esri both
/// require it to be visible on the map itself.
String mapAttributionFor(TileSource base) => switch (base.id) {
      'satellite' => 'Esri, Maxar, Earthstar Geographics',
      'osm' => '© OpenStreetMap contributors',
      _ => 'NOAA, © OpenStreetMap contributors',
    };

/// The credit line, just above the scale bar. [liftPx] raises it clear of
/// other bottom overlays, the same way as NauticalScalebar.
class MapAttribution extends StatelessWidget {
  const MapAttribution({super.key, required this.base, this.liftPx = 0});
  final TileSource base;
  final double liftPx;

  @override
  Widget build(BuildContext context) => IgnorePointer(
        child: Align(
          alignment: Alignment.bottomLeft,
          child: Padding(
            padding: EdgeInsets.only(left: 12, bottom: 38 + liftPx),
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1),
              color: Colors.white70,
              child: Text(
                mapAttributionFor(base),
                style: const TextStyle(color: Colors.black87, fontSize: 9),
              ),
            ),
          ),
        ),
      );
}
