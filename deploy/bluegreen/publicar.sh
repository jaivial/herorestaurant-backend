#!/usr/bin/env bash
# Publica el backend (con la web), el backoffice o los dos, sin cortes. Guía: deploy/DEPLOY-PROD.md
#
#   publicar.sh publicar [--backend[=COMMIT]] [--backoffice[=COMMIT]] [--web=COMMIT] [--sufijo=NOMBRE]
#   publicar.sh cerrar    para la versión de paso, cuando se dé todo por bueno
#   publicar.sh volver    vuelve a la versión anterior, también sin cortes
#   publicar.sh estado    en qué punto está la última publicación
#
# La versión de paso («verde») solo encola los regalos y no arranca los envíos automáticos.
# nginx pasa a ella, se retira la anterior y solo entonces la definitiva empieza a enviar.
# shellcheck disable=SC2015,SC2329 # las órdenes se llaman por su nombre, al final
. "$(dirname "${BASH_SOURCE[0]}")/comun.sh"

uso() { sed -n '4,7s/^# *//p' "${BASH_SOURCE[0]}"; }

cabeza_de_main() { # repositorio pedido
  local main
  main=$(GIT_TERMINAL_PROMPT=0 git -C "$ROOT/$1" ls-remote origin refs/heads/main | cut -f1)
  [ -n "$main" ] || parar "no se puede consultar main de $1"
  [ "$2" = origin/main ] || { [ "${#2}" -ge 7 ] && [[ $main == "$2"* ]]; } || parar "$2 no es la cabeza de main de $1 (${main:0:12}). Solo se publica main"
  echo "$main"
}
coincide() { # pedido guardado
  [ -z "$1" ] && [ -z "$2" ] || { [ -n "$2" ] && { [ "$1" = origin/main ] || [[ $2 == "$1"* && -n $1 ]]; }; }
}

# Deja abierta la publicación a medias, si la hay, o una nueva con los commits fijados.
elegir_publicacion() { # backend backoffice web sufijo
  local previa anterior be='' bo='' web='' sufijo=${4:-$(date +%y%m%d%H%M)}
  previa=$(cat "$BASE/ultima" 2>/dev/null || true)
  if [ -n "$previa" ]; then
    abrir_estado "$previa"
    case ${ETAPA:-} in
      '' | cerrado | vuelta) ;;
      final) [ -n "${COMPROBADO:-}" ] && parar "la publicación $previa está hecha, sin cerrar. Ejecute antes «cerrar» o «volver»" ;;
      volviendo | reponiendo | limpiando-vuelta) parar "la vuelta $previa sigue abierta. Ejecute «volver»" ;;
    esac
    case ${ETAPA:-} in
      levantando | preparado | verde | verde-solo | cambiando-final | final)
        coincide "$1" "${BE:-}" && coincide "$2" "${BO:-}" && { [ -z "$3" ] || coincide "$3" "${WEB:-}"; } ||
          parar "hay otra publicación a medias ($previa). Repita su orden para terminarla o ejecute «volver»"
        decir "sigue la publicación $SUFIJO (etapa: $ETAPA)"
        return 0
        ;;
    esac
  fi
  if [ -n "$1" ]; then
    be=$(cabeza_de_main backend "$1") || exit 1
    web=$(cabeza_de_main preactvillacarmen "${3:-origin/main}") || exit 1
  fi
  [ -z "$2" ] || bo=$(cabeza_de_main backoffice "$2") || exit 1
  if [ -n "$previa" ] && [ -z "${ETAPA:-}" ] && [ "${BE:-} ${WEB:-} ${BO:-}" = "$be $web $bo" ] && [ "${4:-$previa}" = "$previa" ]; then
    decir "sigue la publicación $SUFIJO: no había cambiado nada"
    return 0
  fi
  [ ! -e "$BASE/$sufijo" ] || parar "ya hay una publicación $sufijo: use otro --sufijo"
  # La última que cambió algo: es la que deshace «volver» si esta no llega a cambiar nada.
  anterior=$previa
  [ -n "${ETAPA:-}" ] || anterior=${ANTERIOR:-}
  abrir_estado "$sufijo"
  guardar ANTERIOR "$anterior"
  guardar BE "$be"
  guardar WEB "$web"
  guardar BO "$bo"
  echo "$SUFIJO" >"$BASE/ultima"
}

# Lo que hay en marcha es lo que se comprobó al empezar, y es quien envía los mensajes.
revisar_en_marcha() {
  revisar_contenedor "$N" backend
  revisar_contenedor "$P" backoffice
  if dk inspect "$N" | contenedor activa BO_DISABLE_BACKGROUND_WORKERS; then parar "el backend en marcha no tiene envíos automáticos. Hay que saber por qué antes de publicar"; fi
  if dk inspect "$N" | contenedor activa NVC_GIFT_CARDS_QUEUE_ONLY; then parar "el backend en marcha solo encola tarjetas, no las envía"; fi
  [ -z "${IMG_PREVIA_BE:-}" ] || [ "$(imagen_de "$N") $(imagen_de "$P")" = "$IMG_PREVIA_BE $IMG_PREVIA_BO" ] || parar "alguien ha cambiado un contenedor durante la publicación"
  exigir_sin_campanas
}

comprobar() {
  local x libre usadas maximo
  titulo "1. Comprobar, sin escribir"
  exigir_nginx_con_nombres
  probar_nginx || parar "nginx -t falla antes de tocar nada"
  nginx_responde || parar "la web no responde bien antes de empezar"
  existe "$N" && existe "$P" && existe "$PG" || parar "falta alguno de los contenedores $N, $P o $PG"
  for x in "$N" "$P"; do
    [ "$(dk ps --format '{{.Names}}' | grep -c "^$x")" = 1 ] || parar "hay más de un $x en marcha. ¿Está cerrada la publicación anterior?"
  done
  IMG_PREVIA_BE='' revisar_en_marcha
  for x in "$NV" "$PV" "$N_AZUL" "$P_AZUL"; do ! existe "$x" || parar "ya existe $x: use otro --sufijo"; done
  puerto_libre "$VERDE_BE"
  puerto_libre "$VERDE_BO"
  libre=$(df --output=avail -BG / | tail -1 | tr -dc 0-9)
  [ "$libre" -ge "$LIBRE_RAIZ_GB" ] || parar "quedan $libre GB en el disco (mínimo $LIBRE_RAIZ_GB)"
  libre=$(df --output=avail -BG /tmp | tail -1 | tr -dc 0-9)
  [ "$libre" -ge "$LIBRE_TMP_GB" ] || parar "quedan $libre GB en /tmp (mínimo $LIBRE_TMP_GB)"
  libre=$(awk '/MemAvailable/ {print int($2/1048576)}' /proc/meminfo)
  [ "$libre" -ge "$MEMORIA_LIBRE_GB" ] || parar "solo hay $libre GB de memoria libre (mínimo $MEMORIA_LIBRE_GB)"
  usadas=$(sql "SELECT count(*) FROM pg_stat_activity")
  maximo=$(sql "SHOW max_connections")
  [ $((maximo - usadas)) -ge "$CONEXIONES_LIBRES" ] || parar "la base admite $maximo conexiones y ya usa $usadas: no caben dos backends"
  decir "memoria libre: $libre GB; conexiones de la base: $usadas de $maximo"
  guardar IMG_PREVIA_BE "$(imagen_de "$N")"
  guardar IMG_PREVIA_BO "$(imagen_de "$P")"
  mapa_de "$PUERTO_BE" "$ESTADO/mapa-antes" || parar "no se puede leer el mapa del sitio"
  ! con_be || revisar_migraciones
  revisar_clientes
}
# Dos versiones comparten la base durante el cambio: las migraciones se aplican antes de publicar.
revisar_migraciones() {
  local antes nuevas
  read -r antes _ <<<"$(commit_de "$IMG_PREVIA_BE")"
  git -C "$ROOT/backend" fetch --quiet origin
  if [ -z "$antes" ] || ! nuevas=$(git -C "$ROOT/backend" diff --name-only --diff-filter=d "$antes" "$BE" -- 'docs/pgnative/*.pg.sql' 'internal/db/migrations/*.sql' 2>/dev/null); then
    confirmar "No consta el commit que está en marcha. Si hay migraciones nuevas en docs/pgnative o internal/db/migrations, tienen que estar aplicadas ya en PostgreSQL." MIGRADO
  elif [ -n "$nuevas" ]; then
    sed 's/^/   migración nueva o cambiada: /' <<<"$nuevas"
    confirmar "Tienen que estar aplicadas ya en PostgreSQL, y servir también para la versión que está en marcha." MIGRADO
  else
    decir "sin migraciones nuevas desde ${antes:0:12}"
  fi
}
# Al terminar, los puertos solo escuchan en 127.0.0.1: quien entre por otra dirección dejaría de llegar.
revisar_clientes() {
  local puertos=("$PUERTO_BE" "$PUERTO_BO") p
  for _ in $(seq 40); do
    for p in "${puertos[@]}"; do ss -tnH state established "( sport = :$p )" | awk '{sub(/:[0-9]+$/, "", $4); print $3, "desde", $4}' | sed -E 's/\[::ffff:([0-9.]+)\]/\1/g' | grep -vE '^(127\.|\[::1\])' || true; done
    sleep 0.25
  done | sort | uniq -c >"$SEC/clientes"
  [ ! -s "$SEC/clientes" ] || {
    sed 's/^/   /' "$SEC/clientes"
    confirmar "Alguien usa los puertos ${puertos[*]} sin pasar por 127.0.0.1. Dejará de poder hacerlo." SEGUIR
  }
}

imagen_lista() { [ "$(commit_de "$1")" = "$2" ]; } # imagen «commit web»
construir_imagenes() {
  titulo "3. Construir las imágenes"
  dk tag "$IMG_PREVIA_BE" "$IMG_BE:$TAG"
  dk tag "$IMG_PREVIA_BO" "$IMG_BO:$TAG"
  decir "imágenes para volver atrás: :$TAG"
  ENS=$(mktemp -d /tmp/nvc-build-XXXXXX)
  if con_be && ! imagen_lista "$IMG_BE:$SUFIJO" "$BE $WEB"; then
    (umask 022
      exportar backend "$BE" "$ENS/backend"
      exportar preactvillacarmen "$WEB" "$ENS/preactvillacarmen")
    # Sin caché: una vez sirvió un binario viejo con ficheros correctos (2026-10-20).
    construir "backend y web" backend.log dk build --no-cache --label "org.opencontainers.image.revision=$BE" --label "nvc.web=$WEB" \
      -t "$IMG_BE:$SUFIJO" -f "$ENS/backend/Dockerfile.prod" "$ENS"
  fi
  if con_bo && ! imagen_lista "$IMG_BO:$SUFIJO" "$BO "; then
    (umask 022; exportar backoffice "$BO" "$ENS/backoffice")
    construir backoffice backoffice.log dk build --label "org.opencontainers.image.revision=$BO" \
      -t "$IMG_BO:$SUFIJO" -f "$ENS/backoffice/Dockerfile.prod" "$ENS/backoffice"
  fi
  rm -rf "$ENS"
  ENS=''
  if con_be; then
    imagen_lista "$IMG_BE:$SUFIJO" "$BE $WEB" || parar "la imagen del backend no es la del commit fijado"
    revisar_imagen_web "$IMG_BE:$SUFIJO" "$IMG_PREVIA_BE"
  fi
  if con_bo; then
    imagen_lista "$IMG_BO:$SUFIJO" "$BO " || parar "la imagen del backoffice no es la del commit fijado"
    revisar_imagen_panel "$IMG_BO:$SUFIJO"
  fi
  decir "imágenes listas"
}
imagen_panel() { if con_bo; then echo "$IMG_BO:$SUFIJO"; else echo "$IMG_PREVIA_BO"; fi; }

probar_motor() { # Antes de tocar nada: el motor sabe congelar, y lo que se para no vuelve solo
  PRUEBA=nvc-prueba-pausa-$$
  dk run -d --name "$PRUEBA" --restart unless-stopped --network none --entrypoint sleep "$IMG_PREVIA_BE" 300 >/dev/null || parar "no se puede crear el contenedor de prueba"
  congelar "$PRUEBA" && [ "$(estado_de "$PRUEBA")" = paused ] || parar "el motor no sabe congelar contenedores"
  descongelar "$PRUEBA"
  en_marcha "$PRUEBA" || parar "el contenedor de prueba no ha vuelto tras congelarlo"
  congelar "$PRUEBA"
  matar "$PRUEBA"
  sleep 3
  ! en_marcha "$PRUEBA" || parar "un contenedor parado vuelve a arrancar solo"
  dk rm -f -v "$PRUEBA" >/dev/null
  PRUEBA=''
}
quitar_verde() {
  descartar "$PV"
  descartar "$NV"
}
descartar_verde() { # texto
  quitar_verde
  guardar ETAPA ''
  parar "$1. La web sigue como estaba"
}
verde_solo_encola_regalos() {
  dk inspect "$NV" | contenedor activa NVC_GIFT_CARDS_QUEUE_ONLY &&
    dk logs "$NV" 2>&1 | grep -Fc '[gift_cards_v1] queue only: provider calls disabled' >/dev/null
}
exigir_verde_solo_encola_regalos() {
  ! con_be || verde_solo_encola_regalos ||
    parar "no se puede acreditar que la versión de paso solo encole tarjetas. No se cambiará el ejecutor"
}
levantar_al_lado() {
  local t0 cambios origen=$PUERTO_BE
  titulo "4. Levantar la versión nueva al lado"
  revisar_en_marcha
  guardar ETAPA levantando
  quitar_verde
  if con_be; then
    probar_motor
    origen=$VERDE_BE
    t0=$SECONDS
    cambios=("PORT=$VERDE_BE" NVC_LOOPBACK_ONLY=1 BO_DISABLE_BACKGROUND_WORKERS=1 NVC_GIFT_CARDS_QUEUE_ONLY=1 "BACKOFFICE_INTERNAL_URL=http://127.0.0.1:$VERDE_BO")
    crear "$NV" "$N" "$IMG_BE:$SUFIJO" "$OVERRIDES" "${cambios[@]}" || descartar_verde "no se ha podido crear el backend nuevo"
    esperar_puerto "$VERDE_BE" /healthz 60 || descartar_verde "el backend nuevo no arranca"
    decir "el backend nuevo ha arrancado en $((SECONDS - t0)) s"
    [ $((SECONDS - t0)) -le "$ARRANQUE_MAX" ] || descartar_verde "tarda más de $ARRANQUE_MAX s en arrancar: al terminar podría contestar dos veces algún mensaje del bot"
    comprobar_creado "$NV" "$OVERRIDES" "${cambios[@]%%=*}" || descartar_verde "el backend nuevo no tiene la misma configuración"
    dk logs "$NV" 2>&1 | grep -c 'background loops disabled' >/dev/null || descartar_verde "el backend nuevo ha arrancado con los envíos automáticos"
    verde_solo_encola_regalos || descartar_verde "el backend de paso no acredita que solo encole tarjetas"
    exigir_solo_local "$VERDE_BE" || descartar_verde "el backend nuevo es accesible desde fuera"
  fi
  cambios=("PORT=$VERDE_BO" NVC_LOOPBACK_ONLY=1 "BACKEND_ORIGIN=http://127.0.0.1:$origen")
  crear "$PV" "$P" "$(imagen_panel)" /dev/null "${cambios[@]}" || descartar_verde "no se ha podido crear el panel nuevo"
  panel_bien "$VERDE_BO" || descartar_verde "el panel nuevo no arranca"
  comprobar_creado "$PV" /dev/null "${cambios[@]%%=*}" || descartar_verde "el panel nuevo no tiene la misma configuración"
  exigir_solo_local "$VERDE_BO" || descartar_verde "el panel nuevo es accesible desde fuera"
  ! con_be || misma_web "$VERDE_BE" "$PUERTO_BE" || descartar_verde "la versión nueva no responde como la actual"
  guardar ETAPA preparado
}

cambiar() {
  local v
  titulo "5. Pasar los clientes a la versión nueva"
  read -ra v <<<"$(puertos_verdes)"
  revisar_en_marcha
  exigir_verde_solo_encola_regalos
  ! con_be || misma_web "$VERDE_BE" "$PUERTO_BE" || parar "la versión nueva no responde como la actual. No se ha cambiado nada. Para quitarla: «volver»"
  panel_bien "$VERDE_BO" || parar "el panel nuevo no responde. No se ha cambiado nada. Para quitarlo: «volver»"
  exigir_vigilante
  decir "Hasta el final no hay que lanzar campañas ni imágenes con IA."
  ! con_be || decir "Conviene completar el relevo seguido. Los recordatorios que queden en cola se ponen al día solos."
  confirmar "Va a cambiar nginx a los puertos ${v[*]}. La versión actual sigue en marcha." CAMBIAR
  guardar T_CAMBIO "$(hora_base)"
  guardar T_PRIMERO "$T_CAMBIO"
  guardar ETAPA verde
  # Aunque nginx restaure el destino anterior, verde pudo aceptar peticiones.
  conmutar "${v[@]}" || parar "no se pudo confirmar el cambio. Ejecute «volver» para drenar la versión de paso"
}
retirar_anterior() {
  titulo "6. Retirar la versión anterior"
  exigir_verde_solo_encola_regalos
  nginx_en "$(puertos_verdes)" || parar "nginx no apunta a la versión nueva. Ejecute «volver»"
  guardar T_CAMBIO "$(hora_base)"
  ! con_be || revisar_mapa "$VERDE_BE" || parar "faltan páginas en la versión nueva. Ejecute «volver»"
  exigir_vigilante
  ! con_be || drenar_seguro "$PUERTO_BE" "web anterior" "$ESPERA_WEB_VIEJA"
  guardar ETAPA verde-solo
}

deshacer_definitiva() { # texto
  parar "$1. La web sigue en la de paso. Repita «publicar» o ejecute «volver»"
}
dejar_definitiva() {
  local t0
  titulo "7. La versión definitiva, en los puertos de siempre"
  exigir_verde_solo_encola_regalos
  nginx_en "$(puertos_verdes)" || parar "nginx no apunta a la versión nueva. Ejecute «volver»"
  exigir_vigilante
  exigir_sin_campanas
  decir "Los clientes están en la versión nueva. Es el momento de mirar la web y el panel."
  decir "Lo anterior queda guardado, parado, como …-azul-$SUFIJO."
  confirmar "Va a arrancar la versión definitiva y a pasar a ella." DEFINITIVA
  drenar_seguro "$PUERTO_BO" "panel anterior" "$ESPERA_PANEL_VIEJO"
  if con_be; then
    # Un «volver» cortado, o un reinicio del servidor, deja la anterior en marcha y enviando.
    if ! existe "$N_AZUL"; then
      [ "$(imagen_de "$N")" = "$IMG_PREVIA_BE" ] || parar "el backend que se va a retirar no es el anterior"
      case $(estado_de "$N") in
        running | paused)
          sleep "$MARGEN_TAREAS"
          congelar_limpio "$N" "$PUERTO_BE" legado
          regalos_admiten_corte || parar "el anterior tiene reintentos sin acuses verificables. La web sigue en la de paso. Revise las entregas con el proveedor antes de repetir «publicar»"
          matar "$N"
          [ "$(estado_de "$N")" = exited ] || parar "el ejecutor anterior no está parado"
          CONGELADO=''
          ;;
        exited) ;;
        *) parar "no se puede confirmar el estado del backend anterior" ;;
      esac
      if ! regalos_admiten_corte; then
        revivir "$N"
        parar "el anterior tiene reintentos sin acuses verificables o no se pudo comprobar. Se mantiene la web de paso y el ejecutor anterior. Revise las entregas con el proveedor antes de repetir «publicar»"
      fi
      apartar "$N" "$N_AZUL"
    fi
    [ "$(estado_de "$N_AZUL")" = exited ] || parar "el ejecutor anterior no está parado"
    quitar_definitiva
    puerto_libre "$PUERTO_BE"
    dk tag "$IMG_BE:$SUFIJO" "$IMG_BE:privileged"
    esperar_sin_trabajo AL_ARRANCAR 240 || parar "hay mensajes a medias y al arrancar se contestarían dos veces. La web no se corta. Repita la misma orden"
    t0=$SECONDS
    crear "$N" "$N_AZUL" "$IMG_BE:privileged" "$OVERRIDES" NVC_LOOPBACK_ONLY=1 NVC_GIFT_CARDS_QUEUE_ONLY=0 BO_DISABLE_BACKGROUND_WORKERS=0 || deshacer_definitiva "no se ha podido crear el backend definitivo"
    esperar_puerto "$PUERTO_BE" /healthz $((ARRANQUE_MAX - (SECONDS - t0))) || deshacer_definitiva "el backend definitivo no arranca a tiempo"
    comprobar_creado "$N" "$OVERRIDES" NVC_LOOPBACK_ONLY NVC_GIFT_CARDS_QUEUE_ONLY BO_DISABLE_BACKGROUND_WORKERS || deshacer_definitiva "el backend definitivo no tiene la misma configuración"
    exigir_solo_local "$PUERTO_BE" || deshacer_definitiva "el backend definitivo es accesible desde fuera"
  fi
  if con_bo; then
    apartar "$P" "$P_AZUL"
    descartar "$P"
    puerto_libre "$PUERTO_BO"
    dk tag "$IMG_BO:$SUFIJO" "$IMG_BO:privileged"
    crear "$P" "$P_AZUL" "$IMG_BO:privileged" /dev/null NVC_LOOPBACK_ONLY=1 || deshacer_definitiva "no se ha podido crear el panel definitivo"
    comprobar_creado "$P" /dev/null NVC_LOOPBACK_ONLY || deshacer_definitiva "el panel definitivo no tiene la misma configuración"
  else
    revivir "$P"
  fi
  panel_bien "$PUERTO_BO" || deshacer_definitiva "el panel definitivo no arranca"
  ! con_bo || exigir_solo_local "$PUERTO_BO" || deshacer_definitiva "el panel definitivo es accesible desde fuera"
  ! con_be || misma_web "$PUERTO_BE" "$VERDE_BE" || deshacer_definitiva "la versión definitiva no responde como la de paso"
  guardar T_CAMBIO "$(hora_base)"
  guardar ETAPA cambiando-final
}
pasar_definitiva() {
  if [ "$(puertos_actuales)" = "$PUERTO_BE $PUERTO_BO" ]; then
    nginx_en "$PUERTO_BE $PUERTO_BO" || parar "no se confirma el cambio a la definitiva. Ejecute «volver»"
  else
    exigir_verde_solo_encola_regalos
    nginx_en "$(puertos_verdes)" || parar "nginx no apunta a la versión de paso. Ejecute «volver»"
    conmutar "$PUERTO_BE" "$PUERTO_BO" || parar "no se pudo confirmar el cambio. Repita «publicar» o ejecute «volver»"
  fi
  guardar ETAPA final
}
comprobar_final() {
  titulo "8. Comprobar"
  nginx_responde || parar "la web no responde bien. Ejecute «volver»"
  ! con_be || imagen_lista "$(imagen_de "$N")" "$BE $WEB" || parar "el backend en marcha no es el commit pedido. Ejecute «volver»"
  ! con_bo || imagen_lista "$(imagen_de "$P")" "$BO " || parar "el panel en marcha no es el commit pedido. Ejecute «volver»"
  decir "en marcha, los commits pedidos"
  ! con_be || revisar_mapa "$PUERTO_BE" || parar "faltan páginas. Ejecute «volver»"
  drenar "$VERDE_BO" "panel de paso" "$ESPERA_PANEL_VIEJO"
  if con_be; then
    drenar "$VERDE_BE" "web de paso" "$ESPERA_WEB_VIEJA"
    avisar_recordatorios
    revisar_pausas "$T_PRIMERO"
  fi
  exigir_vigilante
  guardar COMPROBADO 1
  titulo "Publicado. La versión de paso sigue en marcha por si hay que volver"
  decir "Cuando se dé todo por bueno: la misma orden con «cerrar». Para deshacer: «volver»."
}

publicar() {
  local arg be='' bo='' web='' sufijo=''
  for arg in "$@"; do
    case $arg in
      --backend) be=origin/main ;;
      --backend=?*) be=${arg#*=} ;;
      --backoffice) bo=origin/main ;;
      --backoffice=?*) bo=${arg#*=} ;;
      --web=?*) web=${arg#*=} ;;
      --sufijo=?*) sufijo=${arg#*=} ;;
      *) uso >&2; parar "no se entiende «$arg»" ;;
    esac
  done
  [ -n "$be$bo" ] || { uso >&2; parar "falta --backend, --backoffice o los dos"; }
  [ -z "$web" ] || [ -n "$be" ] || parar "la web va dentro de la imagen del backend: --web necesita --backend"
  [[ $sufijo =~ ^[a-z0-9]*$ ]] || parar "el sufijo solo admite minúsculas y números"
  elegir_publicacion "$be" "$bo" "$web" "$sufijo"
  titulo "Publicación $SUFIJO"
  ! con_be || decir "backend ${BE:0:12} con la web ${WEB:0:12}"
  ! con_bo || decir "backoffice ${BO:0:12}"
  abrir_sudo
  if [ -z "${ETAPA:-}" ]; then
    comprobar
    confirmar "Va a copiar la base, construir las imágenes y arrancarlas al lado. Los clientes siguen en la versión actual." PREPARAR
    titulo "2. Copiar la base"
    copiar_base
    construir_imagenes
  fi
  abrir_vigilante
  case ${ETAPA:-} in '' | levantando) levantar_al_lado ;; esac
  [ "$ETAPA" != preparado ] || cambiar
  [ "$ETAPA" != verde ] || retirar_anterior
  [ "$ETAPA" != verde-solo ] || dejar_definitiva
  [ "$ETAPA" != cambiando-final ] || pasar_definitiva
  comprobar_final
}

cerrar() {
  titulo "Cerrar la publicación $SUFIJO"
  [ "${ETAPA:-}" = final ] || parar "no hay nada que cerrar (etapa: ${ETAPA:-ninguna})"
  abrir_sudo
  nginx_en "$PUERTO_BE $PUERTO_BO" || parar "nginx no apunta a los puertos de siempre, o la web no responde bien"
  ! con_be || esperar_bot 60 || parar "el bot aún contesta mensajes en la versión de paso. Repita dentro de un minuto"
  confirmar "Va a parar la versión de paso. La web no se corta." CERRAR
  drenar_seguro "$VERDE_BO" "panel de paso" "$ESPERA_PANEL_VIEJO"
  ! con_be || drenar_seguro "$VERDE_BE" "web de paso" "$ESPERA_WEB_VIEJA"
  matar "$PV"
  ! con_be || matar "$NV"
  nginx_responde || parar "la web no responde bien. Ejecute «volver»"
  guardar ETAPA cerrado
  titulo "Cerrada"
  decir "Contenedores parados. Los de $SUFIJO sirven para volver atrás; los anteriores se pueden borrar con docker rm:"
  dk ps -a --filter status=exited --format '{{.Names}}' | grep -E "^($N|$P)-" | sed 's/^/     /' || true
}

volver() {
  titulo "Volver a la versión anterior a $SUFIJO, sin cortes"
  local v
  read -ra v <<<"$(puertos_verdes)"
  case ${ETAPA:-} in
    '' | vuelta) parar "no se ha cambiado nada: no hay a qué volver" ;;
    levantando | preparado)
      abrir_sudo
      nginx_en "$PUERTO_BE $PUERTO_BO" || parar "nginx no apunta a los puertos de siempre, o la web no responde bien: hay que mirarlo a mano"
      confirmar "Los clientes no han usado la versión nueva. Va a borrar sus contenedores." VOLVER
      quitar_verde
      guardar ETAPA ''
      titulo "Hecho"
      return 0
      ;;
  esac
  abrir_sudo
  abrir_vigilante
  confirmar "Va a volver a la versión anterior. Las reservas y los cambios en la base se conservan." VOLVER

  case $ETAPA in
    cambiando-final | final | cerrado)
      ! con_be || regalos_admiten_volver ||
        parar "volver podría repetir envíos de regalos. Deje al backend compatible resolverlos y repita «volver»"
      [ "$(imagen_de "$P")" = "$(dk image inspect "$(imagen_panel)" --format '{{.Id}}')" ] || parar "el panel en marcha no es el de esta publicación"
      ! con_be || [ "$(imagen_de "$N")" = "$(dk image inspect "$IMG_BE:$SUFIJO" --format '{{.Id}}')" ] || parar "el backend en marcha no es el de esta publicación"
      guardar ETAPA volviendo
      ;;
    verde | verde-solo) guardar ETAPA volviendo ;;
  esac
  if [ "$ETAPA" = volviendo ]; then
    if { con_be && existe "$N_AZUL"; } || { con_bo && existe "$P_AZUL"; }; then
      titulo "1. Drenar el definitivo con la web en la versión de paso"
      exigir_verde_solo_encola_regalos
      ! con_be || revivir "$NV"
      revivir "$PV"
      ! con_be || esperar_puerto "$VERDE_BE" /healthz 60 || parar "la versión de paso no responde"
      esperar_puerto "$VERDE_BO" /login 60 || parar "el panel de paso no responde"
      if [ "$(puertos_actuales)" = "${v[*]}" ]; then
        nginx_en "${v[*]}" || parar "no se confirma que el tráfico esté en la versión de paso"
      else
        conmutar "${v[@]}" || parar "no se pudo pasar el tráfico a la versión de paso"
      fi
      guardar T_CAMBIO "$(hora_base)"
      drenar_seguro "$PUERTO_BO" "panel definitivo" "$ESPERA_PANEL_VIEJO"
      if con_be; then
        case $(estado_de "$N") in
          no-existe) ;;
          *) [ "$(imagen_de "$N")" = "$(dk image inspect "$IMG_BE:$SUFIJO" --format '{{.Id}}')" ] || parar "no se puede acreditar qué backend definitivo está en los puertos de siempre" ;;
        esac
        quitar_definitiva volver
      fi
    fi
    # Desde aquí el definitivo ya no puede producir acuses. Verde solo encola,
    # también si se interrumpe la vuelta entre el renombrado y el arranque.
    guardar ETAPA reponiendo
  fi

  if [ "$ETAPA" = reponiendo ]; then
    titulo "2. Volver a la versión anterior"
    if con_be && existe "$N_AZUL"; then
      [ "$(estado_de "$N")" = no-existe ] || parar "no se puede confirmar que el definitivo esté retirado; no se repone el ejecutor anterior"
      reponer "$N" "$N_AZUL"
    fi
    ! con_bo || reponer "$P" "$P_AZUL"
    if con_be && [ "$(estado_de "$N")" != running ] && [ "$(estado_de "$N")" != paused ]; then
      esperar_sin_trabajo AL_ARRANCAR 180 || parar "hay mensajes a medias. La web sigue en la versión de paso. Repita «volver»"
    fi
    ! con_be || revivir "$N"
    revivir "$P"
    esperar_puerto "$PUERTO_BE" /healthz 60 && [ "$(local_de "$PUERTO_BE" /reservas)" = 200 ] || parar "la web anterior no responde"
    esperar_puerto "$PUERTO_BO" /login 60 || parar "el panel anterior no responde"
    if [ "$(puertos_actuales)" = "$PUERTO_BE $PUERTO_BO" ]; then
      nginx_en "$PUERTO_BE $PUERTO_BO" || parar "no se confirma la vuelta a la versión anterior"
    else
      conmutar "$PUERTO_BE" "$PUERTO_BO" || parar "no se pudo confirmar la vuelta a la versión anterior"
    fi
    guardar T_CAMBIO "$(hora_base)"
    ! con_be || dk tag "$IMG_BE:$TAG" "$IMG_BE:privileged"
    ! con_bo || dk tag "$IMG_BO:$TAG" "$IMG_BO:privileged"
    guardar ETAPA limpiando-vuelta
  fi
  nginx_en "$PUERTO_BE $PUERTO_BO" || parar "no se para la versión de paso sin confirmar el destino del tráfico"
  drenar_seguro "$VERDE_BO" "panel de paso" "$ESPERA_PANEL_VIEJO"
  if con_be; then
    drenar_seguro "$VERDE_BE" "web de paso" "$ESPERA_WEB_VIEJA"
    sleep "$MARGEN_TAREAS"
    esperar_bot 180 || parar "el bot aún contesta mensajes en la versión de paso. La web ya está en la anterior. Repita «volver»"
  fi
  quitar_verde
  # La anterior ya enviaba recordatorios mientras los clientes seguían en la de paso.
  ! con_be || revisar_pausas "$T_PRIMERO"
  ! con_be || revisar_mapa "$PUERTO_BE" || decir "AVISO: revise el mapa del sitio"
  nginx_responde || parar "la web no responde bien"
  guardar ETAPA vuelta
  titulo "Vuelta atrás terminada"
}

estado() {
  decir "publicación $SUFIJO, etapa: ${ETAPA:-sin cambios}"
  decir "backend ${BE:-(no)} | web ${WEB:-(no)} | backoffice ${BO:-(no)}"
  decir "copia de la base: ${COPIA:-(no)}"
}

# Entre llaves, bash lee el fichero entero antes de empezar: un `git pull` a mitad no lo cambia.
{
  orden=${1:-}
  case $orden in
    publicar | cerrar | volver | estado) shift ;;
    *) uso; [ -z "$orden" ] || [ "$orden" = --help ] || exit 2; exit 0 ;;
  esac
  mkdir -p "$BASE"
  if [ "$orden" != estado ]; then
    [ "$(id -u)" -ne 0 ] || parar "no lo ejecute con sudo: lo pide él mismo cuando lo necesita"
    [ -n "${TMUX:-}" ] || parar "hay que ejecutarlo dentro de tmux: si se corta la conexión, sigue"
    for x in docker jq curl python3 git tar flock pgrep comm ss setsid; do command -v "$x" >/dev/null || parar "falta el programa $x"; done
    exec 9>"$BASE/cerrojo"
    flock -n 9 || parar "ya hay otra publicación en marcha"
  fi
  if [ "$orden" != publicar ]; then
    [ -s "$BASE/ultima" ] || parar "no hay ninguna publicación"
    abrir_estado "$(cat "$BASE/ultima")"
    if [ "$orden" = volver ] && [ -z "${ETAPA:-}" ] && [ -n "${ANTERIOR:-}" ]; then
      decir "la publicación $SUFIJO no llegó a cambiar nada: se vuelve atrás la de antes"
      abrir_estado "$ANTERIOR"
      echo "$SUFIJO" >"$BASE/ultima"
    fi
  fi
  "$orden" "$@"
  exit
}
