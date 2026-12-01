#!/usr/bin/env bash
set -euo pipefail
# CI only. Secret values are supplied by GitHub Actions, not command output or
# the repository. The ephemeral runner keychain and notarization key are removed
# by the workflow's always() cleanup.
mode="${1:-}"
if [[ "$mode" == prepare ]]; then
  : "${RUNNER_TEMP:?}" "${GITHUB_ENV:?}"
  : "${MACOS_DEVELOPER_ID_P12:?missing Developer ID Application certificate}" "${MACOS_DEVELOPER_ID_PASSWORD:?missing certificate password}"
  : "${MACOS_NOTARY_API_KEY_P8:?missing notarization API key}" "${MACOS_NOTARY_KEY_ID:?missing notarization key ID}" "${MACOS_NOTARY_ISSUER_ID:?missing notarization issuer}"
  umask 077
  dir="$RUNNER_TEMP/magterm-signing"
  mkdir -p "$dir"
  printf '%s' "$MACOS_DEVELOPER_ID_P12" | /usr/bin/base64 -D > "$dir/distribution.p12"
  printf '%s' "$MACOS_NOTARY_API_KEY_P8" | /usr/bin/base64 -D > "$dir/notary.p8"
  keychain="$dir/release.keychain-db"
  password="$(openssl rand -hex 32)"
  security create-keychain -p "$password" "$keychain"
  security set-keychain-settings -lut 21600 "$keychain"
  security unlock-keychain -p "$password" "$keychain"
  security import "$dir/distribution.p12" -k "$keychain" -P "$MACOS_DEVELOPER_ID_PASSWORD" -T /usr/bin/codesign >/dev/null
  security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
  security list-keychains -d user -s "$keychain"
  identity="$(security find-identity -v -p codesigning "$keychain" | awk '/"Developer ID Application:/ {print $2}')"
  if [[ ! "$identity" =~ ^[0-9A-F]{40}$ ]]; then echo "Expected exactly one Developer ID Application signing identity" >&2; exit 1; fi
  rm -f "$dir/distribution.p12"
  printf 'MAGTERM_SIGN_IDENTITY=%s\nMAGTERM_REQUIRE_DEVELOPER_ID=1\nMAGTERM_NOTARY_KEY=%s\n' "$identity" "$dir/notary.p8" >> "$GITHUB_ENV"
elif [[ "$mode" == prepare-community ]]; then
  : "${RUNNER_TEMP:?}" "${GITHUB_ENV:?}"
  : "${MACOS_COMMUNITY_P12:?missing community signing identity}" "${MACOS_COMMUNITY_PASSWORD:?missing community signing password}"
  # Pin the public certificate committed by the repository owner. No trust
  # root is added. The temporary signing keychain is not installed globally.
  cert="scripts/signing/community.pem"
  test -f "$cert"
  identity="$(openssl x509 -in "$cert" -noout -fingerprint -sha1 | cut -d= -f2 | tr -d :)"
  [[ "$identity" =~ ^[0-9A-F]{40}$ ]]
  umask 077
  dir="$RUNNER_TEMP/magterm-signing"
  mkdir -p "$dir"
  printf '%s' "$MACOS_COMMUNITY_P12" | /usr/bin/base64 -D > "$dir/community.p12"
  keychain="$dir/release.keychain-db"
  password="$(openssl rand -hex 32)"
  security create-keychain -p "$password" "$keychain"
  security set-keychain-settings -lut 21600 "$keychain"
  security unlock-keychain -p "$password" "$keychain"
  security import "$dir/community.p12" -k "$keychain" -P "$MACOS_COMMUNITY_PASSWORD" -T /usr/bin/codesign >/dev/null
  security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
  # codesign consults the user search list even with --keychain (for
  # certificate-chain resolution). Hosted runners are disposable.
  security list-keychains -d user -s "$keychain"
  security find-identity -p codesigning "$keychain" | grep -F "$identity" >/dev/null
  rm -f "$dir/community.p12"
  # Fail before compiling anything if the imported identity is not usable.
  cp /usr/bin/true "$dir/signing-probe"
  pin="identifier \"dev.magterm.signing-probe\" and certificate leaf = H\"$identity\""
  codesign --force --keychain "$keychain" --sign "$identity" --identifier dev.magterm.signing-probe -r="designated => $pin" "$dir/signing-probe"
  codesign --verify --strict "-R=$pin" "$dir/signing-probe"
  rm "$dir/signing-probe"
  printf 'MAGTERM_COMMUNITY_KEYCHAIN=%s\nMAGTERM_COMMUNITY_SHA1=%s\n' "$keychain" "$identity" >> "$GITHUB_ENV"
elif [[ "$mode" == sign-manifest ]]; then
  : "${RUNNER_TEMP:?}" "${MACOS_COMMUNITY_P12:?}" "${MACOS_COMMUNITY_PASSWORD:?}"
  tag="${2:?tag}"
  dist="${3:?dist}"
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]
  umask 077
  dir="$(mktemp -d "$RUNNER_TEMP/magterm-manifest.XXXXXXXX")"
  trap 'rm -rf "$dir"' EXIT
  printf '%s' "$MACOS_COMMUNITY_P12" | /usr/bin/base64 -D > "$dir/identity.p12"
  cert="scripts/signing/community.pem"
  # Pipe the signing key directly to OpenSSL; never write a plaintext key
  # into the worktree or dist. The encrypted identity stays in runner temp.
  { printf '# magterm release %s\n' "$tag"; cat "$dist/SHA256SUMS.txt"; } > "$dir/sums"
  mv "$dir/sums" "$dist/SHA256SUMS.txt"
  # Older Apple-exported PKCS#12 containers encrypt certificate bags with
  # RC2-40. OpenSSL 3+ disables that decoder by default. Enable it only for
  # importing the existing encrypted container; the detached signature and
  # pinned public-key verification below still use SHA-256 and RSA.
  pkcs12_args=()
  case "$(openssl version)" in
    "OpenSSL "[3-9].*) pkcs12_args=(-legacy) ;;
  esac
  openssl pkcs12 "${pkcs12_args[@]}" -in "$dir/identity.p12" -passin env:MACOS_COMMUNITY_PASSWORD -nocerts -nodes |
    openssl dgst -sha256 -sign /dev/stdin -out "$dist/SHA256SUMS.sig" "$dist/SHA256SUMS.txt"
  openssl x509 -in "$cert" -pubkey -noout > "$dir/public.pem"
  openssl dgst -sha256 -verify "$dir/public.pem" -signature "$dist/SHA256SUMS.sig" "$dist/SHA256SUMS.txt"
elif [[ "$mode" == notarize ]]; then
  : "${MAGTERM_NOTARY_KEY:?}" "${MACOS_NOTARY_KEY_ID:?}" "${MACOS_NOTARY_ISSUER_ID:?}"
  file="${2:?archive}"
  result="$(xcrun notarytool submit "$file" --key "$MAGTERM_NOTARY_KEY" --key-id "$MACOS_NOTARY_KEY_ID" --issuer "$MACOS_NOTARY_ISSUER_ID" --wait --output-format json)"
  if [[ "$(jq -r .status <<< "$result")" != Accepted ]]; then
    echo "Apple notarization was not accepted (submission $(jq -r .id <<< "$result"))" >&2
    exit 1
  fi
  echo "Apple notarization accepted"
elif [[ "$mode" == cleanup ]]; then
  : "${RUNNER_TEMP:?}"
  dir="$RUNNER_TEMP/magterm-signing"
  if [[ -e "$dir/release.keychain-db" ]]; then security delete-keychain "$dir/release.keychain-db" || true; fi
  rm -rf "$dir"
else
  echo "prepare | prepare-community | notarize ARCHIVE | cleanup" >&2
  exit 1
fi
