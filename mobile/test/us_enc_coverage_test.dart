import 'package:flutter_test/flutter_test.dart';
import 'package:viam_chartplotter_mobile/map/us_enc_coverage.dart';

// Translated from src/lib/encCoverage.test.ts — keep the cases in sync.
bool inUS(double lon, double lat, int z) {
  final t = tileAt(lon, lat, z);
  return tileFullyInUSWaters(z, t.x, t.y);
}

void main() {
  test('skips OSM in plainly US waters', () {
    expect(inUS(-72.6, 41.1, 9), isTrue); // Long Island Sound
    expect(inUS(-122.45, 37.8, 10), isTrue); // San Francisco Bay
    expect(inUS(-90.0, 29.5, 9), isTrue); // Louisiana coast
    expect(inUS(-81.8, 24.55, 10), isTrue); // Key West
    expect(inUS(-87.0, 43.0, 9), isTrue); // Lake Michigan
    expect(inUS(-157.9, 21.3, 9), isTrue); // Oahu
    expect(inUS(-66.1, 18.5, 10), isTrue); // San Juan
    expect(inUS(-64.93, 18.33, 13), isTrue); // Charlotte Amalie, St Thomas
    expect(inUS(-64.75, 17.75, 10), isTrue); // St Croix
    expect(inUS(-170.7, -14.3, 11), isTrue); // Pago Pago
  });

  test('loads OSM in the British Virgin Islands next to USVI', () {
    expect(inUS(-64.62, 18.42, 12), isFalse); // Road Town, Tortola
    expect(inUS(-64.75, 18.45, 12), isFalse); // Jost Van Dyke
    expect(inUS(-64.4, 18.5, 12), isFalse); // Virgin Gorda
    expect(inUS(-64.33, 18.73, 11), isFalse); // Anegada
    expect(inUS(-64.6, 18.45, 9), isFalse); // the whole BVI at overview zoom
  });

  test('loads OSM in other neighbours the old rectangles swallowed', () {
    expect(inUS(-79.25, 25.73, 11), isFalse); // Bimini, Bahamas
    expect(inUS(-78.7, 26.6, 10), isFalse); // Grand Bahama
    expect(inUS(-82.35, 23.15, 10), isFalse); // Havana
    expect(inUS(-64.78, 32.3, 10), isFalse); // Bermuda
    expect(inUS(-97.3, 23.0, 9), isFalse); // Tamaulipas coast, Mexico
    expect(inUS(-123.37, 48.42, 11), isFalse); // Victoria, BC
    expect(inUS(-125.5, 49.5, 9), isFalse); // Vancouver Island west coast
    expect(inUS(-66.0, 45.2, 10), isFalse); // Bay of Fundy
    expect(inUS(-79.4, 43.6, 10), isFalse); // Toronto, Lake Ontario
    expect(inUS(-132.0, 53.3, 9), isFalse); // Haida Gwaii
    expect(inUS(-173.0, 64.5, 9), isFalse); // Chukotka, Russia
    expect(inUS(-171.75, -13.85, 11), isFalse); // Apia, Samoa
    expect(inUS(-68.5, 18.5, 10), isFalse); // Dominican Republic east coast
  });

  test('loads OSM inland, where there are no ENC cells', () {
    expect(inUS(-98.0, 39.0, 9), isFalse); // Kansas
  });

  test('loads OSM for a tile straddling a coverage edge', () {
    expect(inUS(-126.0, 40.0, 5), isFalse);
    // The chart itself stops here, short of the US limit.
    expect(inUS(-64.93, 18.36, 12), isFalse); // north shore of St Thomas
    expect(inUS(-64.35, 17.6, 12), isFalse); // southeast of St Croix
  });

  test('keeps the Aleutians on both sides of the dateline', () {
    expect(inUS(175.0, 52.5, 8), isTrue);
    expect(inUS(-175.0, 52.5, 8), isTrue);
  });

  test('loads OSM far from the US', () {
    expect(inUS(-40.0, 35.0, 9), isFalse); // mid-Atlantic
    expect(inUS(9.19, 41.9, 9), isFalse); // Tyrrhenian Sea
  });
}
