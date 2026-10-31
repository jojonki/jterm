#!/bin/sh
# Build jterm for macOS, sign it with a Developer ID, notarize and staple the dmg.
#
#   tools/package-mac.sh
#
# Environment:
#   SIGN_IDENTITY   codesign identity (default: the first "Developer ID Application" in the keychain)
#   Notarization (skipped when neither is set):
#     NOTARY_PROFILE                         a profile saved with `xcrun notarytool store-credentials`
#     APPLE_ID, APPLE_TEAM_ID, APPLE_APP_PASSWORD   an Apple ID and an app-specific password
#
# Output: build/bin/jterm-<version>-mac-universal.dmg
set -eu

cd "$(dirname "$0")/.."
version=$(sed -n 's/.*"productVersion": *"\([^"]*\)".*/\1/p' wails.json)
app=build/bin/jterm.app
dmg=build/bin/jterm-$version-mac-universal.dmg

if [ -z "${SIGN_IDENTITY:-}" ]; then
	SIGN_IDENTITY=$(security find-identity -v -p codesigning | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -1)
fi
if [ -z "$SIGN_IDENTITY" ]; then
	echo "no Developer ID Application identity found; set SIGN_IDENTITY" >&2
	exit 1
fi

wails build -clean -platform darwin/universal

# Hardened runtime and a secure timestamp are required for notarization.
codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "$app"
codesign --verify --deep --strict --verbose=2 "$app"

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
ditto "$app" "$stage/jterm.app"
ln -s /Applications "$stage/Applications"
rm -f "$dmg"
hdiutil create -volname jterm -srcfolder "$stage" -fs HFS+ -format UDZO -ov "$dmg"
codesign --force --timestamp --sign "$SIGN_IDENTITY" "$dmg"

if [ -n "${NOTARY_PROFILE:-}" ]; then
	xcrun notarytool submit "$dmg" --keychain-profile "$NOTARY_PROFILE" --wait
elif [ -n "${APPLE_ID:-}" ]; then
	xcrun notarytool submit "$dmg" --apple-id "$APPLE_ID" --team-id "$APPLE_TEAM_ID" --password "$APPLE_APP_PASSWORD" --wait
else
	echo "notarization credentials not set; $dmg is signed but NOT notarized" >&2
	exit 0
fi
# Stapling the dmg lets Gatekeeper accept it offline. The app copied out of it
# is checked online against the same notarization ticket.
xcrun stapler staple "$dmg"
spctl -a -vv -t open --context context:primary-signature "$dmg"
echo "done: $dmg"
