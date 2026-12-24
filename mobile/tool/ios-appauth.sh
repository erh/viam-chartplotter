#!/usr/bin/env bash
# Patch the iOS Info.plist that `flutter create .` regenerates from a bare
# template. Two things it's missing that this app needs:
#
#  1. OAuth redirect scheme (CFBundleURLTypes) so the system routes the
#     post-login callback (<scheme>:/oauthredirect) back into the app; without
#     it the OAuth flow launches Safari and never returns. (Android equivalent:
#     tool/ci-android-appauth.sh.)
#  2. Camera/microphone usage descriptions. viam_sdk pulls in flutter_webrtc,
#     which links AVFoundation; iOS terminates the app on launch if those APIs
#     are reachable with no usage description — the classic "white screen then
#     crash".
#
# macOS only (needs PlistBuddy + Xcode's generated ios/); a no-op elsewhere or
# before `flutter create .`. Idempotent. Run from the app dir (mobile/).
set -euo pipefail

SCHEME="${1:-com.viam.chartplotter}"
PB=/usr/libexec/PlistBuddy
PLIST="ios/Runner/Info.plist"

[ -f "$PLIST" ] || { echo "no $PLIST; skipping iOS plist setup" >&2; exit 0; }
[ -x "$PB" ] || { echo "PlistBuddy not found; skipping (non-macOS?)" >&2; exit 0; }

# Idempotent set-or-add of a string key.
set_str() {
  "$PB" -c "Set :$1 $2" "$PLIST" 2>/dev/null \
    || "$PB" -c "Add :$1 string $2" "$PLIST"
}

# --- WebRTC (viam_sdk) usage descriptions ----------------------------------
# NOTE: no apostrophes in these strings — PlistBuddy parses its -c argument
# itself and an unbalanced quote makes BOTH the Set and the fallback Add fail
# ("Parse Error: Unclosed Quotes"), silently shipping a plist without the key.
# Apple then rejects the binary in processing (ITMS-90683). The verification
# at the bottom guards against regressions.
set_str NSCameraUsageDescription "Shows the boat camera feeds."
set_str NSMicrophoneUsageDescription "Required by the Viam robot connection."
for key in NSCameraUsageDescription NSMicrophoneUsageDescription; do
  "$PB" -c "Print :$key" "$PLIST" >/dev/null 2>&1 || {
    echo "ERROR: $key did not land in $PLIST (PlistBuddy parse failure?)" >&2
    exit 1
  }
done
echo "ensured camera/microphone usage descriptions in $PLIST"

# --- Minimum iOS version ----------------------------------------------------
# bonsoir_darwin (the viam_sdk mDNS dependency) needs iOS >= 13.0; the
# flutter-create template can target lower, which fails pod install with
# "requires a higher minimum iOS deployment version". Pin both the Podfile
# platform line and the Xcode project's deployment target.
IOS_MIN="15.0" # App Store floor from Spring 2027 (ITMS-90068); bonsoir needs >=13
if [ -f ios/Podfile ]; then
  sed -i '' "s/^# platform :ios, '.*'$/platform :ios, '$IOS_MIN'/" ios/Podfile
  sed -i '' "s/^platform :ios, '[0-9.]*'$/platform :ios, '$IOS_MIN'/" ios/Podfile
  # The platform line doesn't reach the pods: each keeps the minimum its
  # author declared (some say 9.0), and Xcode 27 refuses to build below 15.
  if ! grep -q 'raise pods to the app minimum' ios/Podfile; then
    awk -v min="$IOS_MIN" '
      { print }
      /flutter_additional_ios_build_settings\(target\)/ && !done {
        print "    # raise pods to the app minimum"
        print "    target.build_configurations.each do |c|"
        print "      have = c.build_settings[\"IPHONEOS_DEPLOYMENT_TARGET\"].to_f"
        print "      c.build_settings[\"IPHONEOS_DEPLOYMENT_TARGET\"] = \"" min "\" if have < " min
        print "    end"
        done = 1
      }
      END { if (!done) exit 3 }
    ' ios/Podfile > ios/Podfile.tmp || {
      echo "ERROR: Podfile template changed: no post_install hook found" >&2; exit 1
    }
    mv ios/Podfile.tmp ios/Podfile
  fi
  # App Store review rejects a private API call in flutter_webrtc; see the
  # script. It has to run from the Podfile: the plugin's source isn't in place
  # until pod install.
  if ! grep -q 'ios-strip-private-api' ios/Podfile; then
    awk '
      { print }
      /^post_install do \|installer\|/ && !done {
        print "  require File.expand_path(\"../tool/ios-strip-private-api.rb\", __dir__)"
        print "  StripPrivateApi.run(__dir__)"
        done = 1
      }
      END { if (!done) exit 3 }
    ' ios/Podfile > ios/Podfile.tmp || {
      echo "ERROR: Podfile template changed: no post_install hook found" >&2; exit 1
    }
    mv ios/Podfile.tmp ios/Podfile
  fi
else
  echo "ERROR: no ios/Podfile; run flutter pub get first" >&2
  exit 1
fi
if [ -f ios/Runner.xcodeproj/project.pbxproj ]; then
  sed -i '' "s/IPHONEOS_DEPLOYMENT_TARGET = [0-9.]*;/IPHONEOS_DEPLOYMENT_TARGET = $IOS_MIN;/g" \
    ios/Runner.xcodeproj/project.pbxproj
fi
echo "pinned iOS deployment target $IOS_MIN"

# --- Device-GPS fallback (L5) ------------------------------------------------
# geolocator's binary also references the Always location API, so Apple
# requires the combined key even though the app never requests Always
# (ITMS-90683 rejection, Aug 2026). No apostrophes — see the note above.
set_str NSLocationWhenInUseUsageDescription "Shows your phone position when the boat GPS is unavailable."
set_str NSLocationAlwaysAndWhenInUseUsageDescription "Shows your phone position when the boat GPS is unavailable. Location is used only while the app is open."
for key in NSLocationWhenInUseUsageDescription NSLocationAlwaysAndWhenInUseUsageDescription; do
  "$PB" -c "Print :$key" "$PLIST" >/dev/null 2>&1 || {
    echo "ERROR: $key did not land in $PLIST (PlistBuddy parse failure?)" >&2
    exit 1
  }
done
echo "ensured location usage descriptions in $PLIST"

# --- Export compliance ------------------------------------------------------
# Only standard HTTPS/TLS encryption (exempt), declared up front — otherwise
# every TestFlight upload sits in "Missing Compliance" until it's answered
# manually in App Store Connect.
"$PB" -c "Set :ITSAppUsesNonExemptEncryption false" "$PLIST" 2>/dev/null \
  || "$PB" -c "Add :ITSAppUsesNonExemptEncryption bool false" "$PLIST"
echo "ensured export-compliance key in $PLIST"

# --- Local network / mDNS ---------------------------------------------------
# The Viam SDK finds the machine on the LAN via Bonsoir mDNS browsing for the
# `_rpc._tcp` service (the fast on-boat direct connection). iOS silently blocks
# this unless the app declares a local-network usage description AND lists the
# Bonjour service type it browses — otherwise the `<machine>.local` connection
# fails. Add both (idempotent).
set_str NSLocalNetworkUsageDescription "Connects to your Viam machine on the local network."
if ! "$PB" -c "Print :NSBonjourServices" "$PLIST" 2>/dev/null | grep -q "_rpc._tcp"; then
  "$PB" -c "Print :NSBonjourServices" "$PLIST" >/dev/null 2>&1 \
    || "$PB" -c "Add :NSBonjourServices array" "$PLIST"
  "$PB" -c "Add :NSBonjourServices: string _rpc._tcp" "$PLIST"
fi
echo "ensured local-network / mDNS keys in $PLIST"

# --- App name and icon -------------------------------------------------------
# flutter create names the app after the package ("Viam Chartplotter Mobile")
# and ships the Flutter logo. App Store review rejects placeholder icons, so
# swap in ours: one opaque 1024 px image, which Xcode scales to every size.
# The full name, "Checkmate Chart Plotter", is used in the app and the store;
# iOS truncates labels under the icon at about a dozen characters.
set_str CFBundleDisplayName "Checkmate"
ICONSET=ios/Runner/Assets.xcassets/AppIcon.appiconset
[ -d "$ICONSET" ] || { echo "ERROR: no $ICONSET" >&2; exit 1; }
rm -f "$ICONSET"/*.png
cp ios_assets/AppIcon-1024.png "$ICONSET/AppIcon-1024.png"
cat > "$ICONSET/Contents.json" <<'JSON'
{
  "images" : [
    {
      "filename" : "AppIcon-1024.png",
      "idiom" : "universal",
      "platform" : "ios",
      "size" : "1024x1024"
    }
  ],
  "info" : { "author" : "xcode", "version" : 1 }
}
JSON
echo "installed app name and icon"

# --- OAuth redirect scheme --------------------------------------------------
if "$PB" -c "Print :CFBundleURLTypes" "$PLIST" 2>/dev/null | grep -q "$SCHEME"; then
  echo "iOS URL scheme $SCHEME already present in $PLIST"
  exit 0
fi

# Ensure the CFBundleURLTypes array exists, then append a new URL-type entry at
# the next index (count of existing dict entries).
"$PB" -c "Print :CFBundleURLTypes" "$PLIST" >/dev/null 2>&1 \
  || "$PB" -c "Add :CFBundleURLTypes array" "$PLIST"

# `grep -c` exits non-zero on zero matches, which would trip `set -e`; guard it.
idx=$("$PB" -c "Print :CFBundleURLTypes" "$PLIST" 2>/dev/null | grep -c "Dict {" || true)
idx=${idx:-0}

"$PB" -c "Add :CFBundleURLTypes:$idx dict" "$PLIST"
"$PB" -c "Add :CFBundleURLTypes:$idx:CFBundleTypeRole string Editor" "$PLIST"
"$PB" -c "Add :CFBundleURLTypes:$idx:CFBundleURLName string $SCHEME" "$PLIST"
"$PB" -c "Add :CFBundleURLTypes:$idx:CFBundleURLSchemes array" "$PLIST"
"$PB" -c "Add :CFBundleURLTypes:$idx:CFBundleURLSchemes:0 string $SCHEME" "$PLIST"

echo "registered iOS URL scheme $SCHEME in $PLIST"
