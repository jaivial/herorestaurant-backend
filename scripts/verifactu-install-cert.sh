#!/usr/bin/env bash
# Install the VERI*FACTU certificate for the AEAT test environment OUTSIDE the
# repository. Coordination id: verifactu_aeat_sandbox_v1
#
#   scripts/verifactu-install-cert.sh /path/to/certificado.p12
#
# Result (all chmod 600, directory chmod 700):
#   ~/.config/villacarmen/verifactu/cert.p12
#   ~/.config/villacarmen/verifactu/cert.password   (asked without echo)
#   ~/.config/villacarmen/verifactu/verifactu.env   (from .env.verifactu.example, only if missing)
# Override the directory with VERIFACTU_CONFIG_DIR.
set -euo pipefail

src="${1:-}"
if [[ -z "$src" || ! -f "$src" ]]; then
  echo "usage: $0 /path/to/certificado.p12|.pfx" >&2
  exit 2
fi

repo_dir="$(cd "$(dirname "$0")/.." && pwd)"
dir="${VERIFACTU_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/villacarmen/verifactu}"
case "$(realpath -m "$dir")/" in
  "$repo_dir"/*) echo "refusing: $dir is inside the repository" >&2; exit 1 ;;
esac

umask 077
mkdir -p "$dir"
chmod 700 "$dir"
install -m 600 "$src" "$dir/cert.p12"

if [[ -n "${VERIFACTU_CERT_P12_PASSWORD:-}" ]]; then
  password="$VERIFACTU_CERT_P12_PASSWORD"
else
  read -r -s -p "Contraseña del certificado: " password
  echo
fi
printf '%s' "$password" > "$dir/cert.password"
chmod 600 "$dir/cert.password"
unset password

if [[ ! -f "$dir/verifactu.env" ]]; then
  sed -e "s#^VERIFACTU_CERT_P12_PATH=.*#VERIFACTU_CERT_P12_PATH=$dir/cert.p12#" \
      -e "s#^VERIFACTU_CERT_P12_PASSWORD_FILE=.*#VERIFACTU_CERT_P12_PASSWORD_FILE=$dir/cert.password#" \
      "$repo_dir/.env.verifactu.example" > "$dir/verifactu.env"
  chmod 600 "$dir/verifactu.env"
  echo "created $dir/verifactu.env: fill VERIFACTU_OBLIGADO_NIF and VERIFACTU_OBLIGADO_NOMBRE"
fi

echo "certificate installed in $dir"
echo "next: cd $repo_dir && go run ./cmd/verifactu-sandbox check"
