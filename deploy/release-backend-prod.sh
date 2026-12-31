#!/usr/bin/env bash
# Publica el backend y la web, sin cortes. Guía: deploy/DEPLOY-PROD.md
#
#   deploy/release-backend-prod.sh                             main de backend y de la web
#   deploy/release-backend-prod.sh COMMIT [--web=COMMIT]       con los commits de main fijados
#   deploy/release-backend-prod.sh COMMIT --backoffice=COMMIT  los dos a la vez
#   deploy/release-backend-prod.sh cerrar|volver|estado
set -euo pipefail
publicar=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/bluegreen/publicar.sh
case ${1:-} in
  cerrar | volver | estado | --help) exec "$publicar" "$@" ;;
  '' | --*) exec "$publicar" publicar --backend "$@" ;;
  *) exec "$publicar" publicar --backend="$1" "${@:2}" ;;
esac
