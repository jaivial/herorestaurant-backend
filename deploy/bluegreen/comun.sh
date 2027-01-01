# shellcheck shell=bash
# Funciones de publicar.sh. No se ejecuta solo.
set -Eeuo pipefail
umask 077
AQUI=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=config.sh
. "$AQUI/config.sh"
W=https://$WEB_HOST
PANEL=https://$PANEL_HOST
# Pide al nginx de este servidor sin pasar por la CDN.
ORIGEN=(--resolve "$WEB_HOST:443:127.0.0.1" --resolve "$PANEL_HOST:443:127.0.0.1")
COMO_NGINX=(-H "Host: $WEB_HOST" -H 'X-Forwarded-Proto: https')

# El teclado va por el descriptor 3: ninguna orden hija puede comerse una respuesta.
exec 3<&0 </dev/null
SEC=$(mktemp -d /dev/shm/nvc-sec-XXXXXX)
LATIDO='' VIGILANTE='' PRUEBA='' ENS='' CONGELADO=''

titulo() { printf '\n== %s ==\n' "$*"; }
decir() { printf '   %s\n' "$*"; }
parar() {
  printf '\n!! PARAR: %s\n' "$*" >&2
  exit 1
}
al_salir() {
  local rc=$?
  trap '' INT TERM HUP
  trap - ERR
  set +e
  [ -z "$CONGELADO" ] || descongelar "$CONGELADO"
  if [ -n "$VIGILANTE" ]; then
    kill "$VIGILANTE" 2>/dev/null
    wait "$VIGILANTE" 2>/dev/null
    decir_vigilante
  fi
  [ -z "$ENS" ] || rm -rf "$ENS"
  [ -z "$PRUEBA" ] || dk rm -f -v "$PRUEBA" >/dev/null 2>&1
  [ -z "$LATIDO" ] || kill "$LATIDO" 2>/dev/null
  rm -rf "$SEC"
  sudo -k 2>/dev/null
  [ "$rc" -eq 0 ] || printf '\n!! NO ha terminado (código %s). Lea el mensaje de arriba antes de repetir.\n' "$rc" >&2
  exit "$rc"
}
trap al_salir EXIT
trap 'printf "\n!! PARAR: ha fallado una orden (%s, línea %s)\n" "${BASH_SOURCE[0]##*/}" "$LINENO" >&2' ERR
trap 'exit 130' INT
trap 'exit 143' TERM HUP

confirmar() { # texto PALABRA
  local r=''
  printf '\n>> %s\n   Escriba %s y pulse Intro para seguir: ' "$1" "$2"
  read -r -u 3 r || true
  [ "$r" = "$2" ] || parar "no se ha confirmado. No se ha hecho este paso"
}

# --- estado de cada publicación --------------------------------------------------
# ETAPA: vacía (nada cambiado) → levantando → preparado → verde → verde-solo → cambiando-final → final → cerrado.
# Vuelta: volviendo (relevo) → reponiendo (anterior) → limpiando-vuelta (tráfico anterior) → vuelta.
CAMPOS=(BE WEB BO ANTERIOR ETAPA COPIA IMG_PREVIA_BE IMG_PREVIA_BO T_CAMBIO T_PRIMERO COMPROBADO)
abrir_estado() { # sufijo
  unset "${CAMPOS[@]}"
  SUFIJO=$1
  ESTADO=$BASE/$SUFIJO
  VARS=$ESTADO/variables.sh
  mkdir -p "$ESTADO"
  touch "$VARS"
  # shellcheck source=/dev/null
  . "$VARS"
  NV=$N-verde-$SUFIJO PV=$P-verde-$SUFIJO N_AZUL=$N-azul-$SUFIJO P_AZUL=$P-azul-$SUFIJO TAG=pre-$SUFIJO
}
guardar() { # VARIABLE valor
  { grep -v "^$1=" "$VARS" || true; printf '%s=%q\n' "$1" "$2"; } >"$VARS.nuevo"
  mv "$VARS.nuevo" "$VARS"
  printf -v "$1" '%s' "$2"
}
con_be() { [ -n "${BE:-}" ]; }
con_bo() { [ -n "${BO:-}" ]; }
# Puertos de la versión nueva mientras está al lado. Sin backend nuevo, la web no cambia de puerto.
puertos_verdes() { if con_be; then echo "$VERDE_BE $VERDE_BO"; else echo "$PUERTO_BE $VERDE_BO"; fi; }

# --- permisos ----------------------------------------------------------------------
raiz() { sudo -n "$@"; }
dk() { sudo -n docker "$@"; }
abrir_sudo() {
  decir "sudo va a pedir la contraseña. La lee sudo directamente; este script no la ve."
  sudo -v || parar "sudo no ha aceptado la contraseña"
  dk ps >/dev/null 2>&1 || parar "sudo no permite usar docker"
  (trap 'exit 0' TERM; while sleep 50 & wait $!; do sudo -n -v 2>/dev/null || exit 0; done) >/dev/null 2>&1 3<&- 9>&- &
  LATIDO=$!
}

# --- vigilante -----------------------------------------------------------------------
abrir_vigilante() {
  rm -f "$ESTADO/vigilante.json"
  setsid python3 "$AQUI/vigilante.py" "$ESTADO" "$WEB_HOST" "$PANEL_HOST" >/dev/null 2>>"$ESTADO/vigilante.log" 3<&- 9>&- &
  VIGILANTE=$!
  local i
  for ((i = 0; i < 60; i++)); do
    [ ! -s "$ESTADO/vigilante.json" ] || return 0
    sleep 0.5
  done
  parar "el vigilante no arranca"
}
decir_vigilante() { jq -r '"   vigilante: \(.peticiones) peticiones, \(.fallos) fallos"' "$ESTADO/vigilante.json" 2>/dev/null; }
exigir_vigilante() {
  local hora fallos
  read -r hora fallos < <(jq -r '"\(.hora | floor) \(.fallos)"' "$ESTADO/vigilante.json")
  [ $(($(date +%s) - hora)) -le 5 ] || parar "el vigilante se ha parado"
  [ "$fallos" -le "$FALLOS_MAX" ] || parar "el vigilante cuenta $fallos fallos (detalle en $ESTADO/vigilante.log)"
  decir_vigilante
}

# --- contenedores ----------------------------------------------------------------------
contenedor() { python3 "$AQUI/contenedor.py" "$@"; }
existe() {
  local nombres
  nombres=$(dk ps -a --format '{{.Names}}') || parar "no se puede comprobar el inventario de contenedores"
  grep -qx -- "$1" <<<"$nombres"
}
imagen_de() { dk inspect "$1" --format '{{.Image}}'; }
estado_de() {
  local estado
  if estado=$(dk inspect "$1" --format '{{.State.Status}}' 2>/dev/null); then
    echo "$estado"
  elif existe "$1"; then
    return 1
  else
    echo no-existe
  fi
}
en_marcha() { [ "$(estado_de "$1")" = running ]; }
revisar_contenedor() { # contenedor tipo
  dk inspect "$1" | contenedor revisar "$2" || parar "$1 no se puede copiar sin perder configuración"
}
puerto_libre() { [ -z "$(ss -ltnH "( sport = :$1 )")" ] || parar "el puerto $1 está ocupado"; }
exigir_solo_local() { # puerto
  [ -z "$(ss -ltnH "( sport = :$1 )" | awk '$4 !~ /^127\.0\.0\.1:/')" ]
}
esperar_puerto() { # puerto ruta segundos
  local fin=$((SECONDS + $3))
  until curl -fsS -m 2 "http://127.0.0.1:$1$2" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$fin" ] || return 1
    sleep 0.3
  done
}
# Crea un contenedor con el entorno, los montajes y los límites de otro, que puede estar parado.
crear() { # nuevo modelo imagen OVERRIDES|/dev/null CLAVE=VALOR...
  local nuevo=$1 modelo=$2 imagen=$3 overrides=$4 opciones rc=0
  shift 4
  ! existe "$nuevo" || parar "ya existe $nuevo"
  dk inspect "$modelo" >"$SEC/modelo.json" &&
    contenedor huella "$SEC/antes" "$SEC/clave" <"$SEC/modelo.json" &&
    contenedor entorno "$SEC/entorno" "$overrides" "$@" <"$SEC/modelo.json" &&
    contenedor opciones <"$SEC/modelo.json" >"$SEC/opciones" &&
    mapfile -t opciones <"$SEC/opciones" &&
    dk run -d --name "$nuevo" --network host --restart unless-stopped --env-file "$SEC/entorno" "${opciones[@]}" "$imagen" >/dev/null || rc=1
  rm -f "$SEC/entorno" "$SEC/modelo.json"
  [ "$rc" = 0 ] || { descartar "$nuevo"; return 1; }
}
comprobar_creado() { # nuevo OVERRIDES|/dev/null CLAVE...
  dk inspect "$1" | contenedor huella "$SEC/despues" "$SEC/clave" &&
    contenedor comparar "$SEC/antes" "$SEC/despues" "${@:2}"
}
descartar() { ! existe "$1" || dk rm -f "$1" >/dev/null; }
# Congelar deja el contenedor en memoria sin que ejecute nada: ni envíos ni reservas.
congelar() { dk pause "$1" >/dev/null; }
descongelar() { [ "$(estado_de "$1")" != paused ] || dk unpause "$1" >/dev/null; }
matar() { # Con «kill» un contenedor congelado no vuelve a ejecutar nada
  case $(estado_de "$1") in
    paused) dk kill "$1" >/dev/null ;;
    running | restarting) dk stop "$1" >/dev/null ;;
    exited | created | no-existe) return 0 ;;
    *) parar "no se conoce el estado de $1; no se puede retirar" ;;
  esac
  [ "$(estado_de "$1")" = exited ] || parar "$1 no se ha parado"
}
revivir() {
  case $(estado_de "$1") in
    paused) dk unpause "$1" >/dev/null ;;
    running) ;;
    no-existe) parar "no existe $1" ;;
    exited | created) dk start "$1" >/dev/null ;;
    *) parar "no se conoce el estado de $1; no se puede arrancar" ;;
  esac
}
apartar() { # contenedor nombre: lo para y lo guarda. Repetible
  existe "$2" && return 0
  matar "$1"
  dk rename "$1" "$2"
}
reponer() { # nombre guardado
  existe "$2" || return 0
  descartar "$1"
  dk rename "$2" "$1"
}

# --- base de datos -----------------------------------------------------------------------
sql() {
  dk exec -e "PGOPTIONS=-c default_transaction_read_only=on -c TimeZone=UTC${2:+ -c statement_timeout=$2}" "$PG" \
    psql -X -At -F ' ' -U postgres -d "$PGDB" -v ON_ERROR_STOP=1 -c "$1"
}
escribir_sql() { # Una transacción; el error la deshace entera
  dk exec -e PGOPTIONS='-c lock_timeout=5s -c TimeZone=UTC' "$PG" psql -X -q -At -U postgres -d "$PGDB" -v ON_ERROR_STOP=1 -1 -c "$1"
}
copiar_base() {
  local fichero tablas vivas
  mkdir -p "$COPIAS"
  fichero=$COPIAS/nvc-pre-$SUFIJO-$(date -u +%Y%m%d-%H%M%S).dump
  dk exec "$PG" pg_dump -U postgres -Fc -C "$PGDB" >"$fichero" || parar "la copia de la base ha fallado"
  [ -s "$fichero" ] || parar "la copia de la base está vacía"
  tablas=$(dk exec -i "$PG" pg_restore --list <"$fichero" | grep -c 'TABLE DATA' || true)
  vivas=$(sql "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND c.relpersistence<>'t' AND n.nspname NOT LIKE 'pg\_%' AND n.nspname<>'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid='pg_class'::regclass AND d.objid=c.oid AND d.deptype='e')")
  [ "$vivas" -gt 0 ] && [ "$tablas" -ge "$vivas" ] || parar "la base tiene $vivas tablas y la copia $tablas"
  # Lee y descomprime todos los datos; un fichero cortado falla aquí.
  dk exec -i "$PG" pg_restore -f - <"$fichero" >/dev/null || parar "la copia de la base no se puede leer entera"
  guardar COPIA "$fichero"
  decir "$fichero ($(du -h "$fichero" | cut -f1), $tablas tablas), leída entera"
}

# --- envíos a medias ----------------------------------------------------------------------
exigir_sin_campanas() {
  local n
  n=$(sql "SELECT count(*) FROM campaigns WHERE status='sending'")
  [ "$n" = 0 ] || parar "hay una campaña enviándose: con dos versiones a la vez saldrían mensajes repetidos. Espere a que acabe"
  decir "sin campañas enviándose"
}
avisar_recordatorios() {
  local n
  n=$(sql "SELECT count(*) FROM booking_reminder_deliveries WHERE status='pending' AND created_at BETWEEN '$T_PRIMERO+00'::timestamptz - interval '5 minutes' AND now() - interval '2 minutes'")
  [ "$n" = 0 ] || decir "AVISO: $n recordatorio(s) se han quedado a medias y no se reenvían solos"
}
# Mensajes que un proceso ha empezado y no ha cerrado. Los del bot dependen de quién los tenga:
#   DE_ANTES     los que llegaron antes del cambio de nginx, es decir, a la versión que se retira
#   AL_ARRANCAR  los que un backend con envíos automáticos volvería a contestar al arrancar
# El bot tarda como mucho 3 minutos por turno: uno de hace más de 10 no lo tiene nadie, y esperarlo
# dejaría la publicación parada. Lo contesta el siguiente backend con envíos al arrancar.
DE_ANTES() { echo "created_at <= '$T_CAMBIO+00'"; }
AL_ARRANCAR() { echo "created_at < now() - interval '$((15 - ARRANQUE_MAX - 1)) seconds'"; }
a_medias() { # DE_ANTES | AL_ARRANCAR, [legado | reserva]
  local regalos=0
  # Arrancar al único ejecutor no tiene que esperar a los pagos que dejó en cola
  # la versión de paso. Al retirar al legado, cualquier trabajo vencido pudo
  # enviarse ya sin reserva; al retirar al nuevo, solo el pending con intentos.
  if [ "$1" = DE_ANTES ]; then
    case $2 in
      legado) regalos="(SELECT count(*) FROM gift_card_deliveries WHERE status='pending'
        OR (status='retrying' AND next_attempt_at <= (statement_timestamp() AT TIME ZONE 'Europe/Madrid')))" ;;
      reserva) regalos="(SELECT count(*) FROM gift_card_deliveries WHERE status='pending' AND attempts > 0)" ;;
      *) return 1 ;;
    esac
  fi
  sql "SELECT (SELECT count(*) FROM message_deliveries WHERE status='pending' AND locked_at > now() - interval '5 minutes')
    + (SELECT count(*) FROM bot_inbound_queue WHERE state IN ('pending','running') AND created_at > now() - interval '10 minutes' AND $("$1"))
    + $regalos
    + (SELECT count(*) FROM campaigns WHERE status='sending')
    + (SELECT count(*) FROM booking_reminder_deliveries WHERE status='pending' AND created_at > now() - interval '5 minutes')" 5s
}
esperar_sin_trabajo() { # DE_ANTES|AL_ARRANCAR segundos [legado | reserva]
  local fin=$((SECONDS + $2)) n
  while :; do
    n=$(a_medias "$1" "${3:-}") && [[ $n =~ ^[0-9]+$ ]] || return 1
    [ "$n" != 0 ] || return 0
    [ "$SECONDS" -lt "$fin" ] || return 1
    sleep 0.2
  done
}
# La versión que se retira ya no recibe mensajes: espera a que conteste los que tenía.
esperar_bot() { # segundos
  local fin=$((SECONDS + $1))
  until [ "$(sql "SELECT count(*) FROM bot_inbound_queue WHERE state IN ('pending','running') AND created_at > now() - interval '10 minutes' AND $(DE_ANTES)")" = 0 ]; do
    [ "$SECONDS" -lt "$fin" ] || return 1
    sleep 1
  done
}
conexiones() {
  # Un cliente puede cerrar su mitad mientras el backend aún procesa su petición.
  ss -tanH "( sport = :$1 )" | awk '$1 ~ /^(ESTAB|CLOSE-WAIT|SYN-RECV)$/ { ++n } END { print n+0 }'
}
drenar() { # puerto nombre segundos [estricto]
  local fin=$((SECONDS + $3)) n
  decir "esperando a que terminen las peticiones de $2 (puerto $1)"
  while :; do
    n=$(conexiones "$1") && [[ $n =~ ^[0-9]+$ ]] || return 1
    [ "$n" != 0 ] || { decir "$2: sin conexiones"; return 0; }
    [ "$SECONDS" -lt "$fin" ] || break
    sleep 1
  done
  [ "${4:-}" != estricto ] || return 1
  decir "$2: quedan $n conexiones tras $3 s. Son pantallas del panel o chats abiertos: se reconectan solos."
}
drenar_seguro() { # puerto nombre segundos
  drenar "$1" "$2" "$3" estricto ||
    parar "no se puede confirmar que $2 haya terminado de atender HTTP; sigue en marcha. Repita cuando se cierren las conexiones"
}
# Tras congelar, repetir las dos comprobaciones: no cortar un pago ni un
# envío iniciado entre el drenado y la pausa.
congelar_limpio() { # contenedor puerto legado|reserva
  local i n c
  descongelar "$1"
  for ((i = 0; i < 30; i++)); do
    esperar_sin_trabajo DE_ANTES 300 "$3" || break
    drenar_seguro "$2" "$1" "$ESPERA_WEB_VIEJA"
    CONGELADO=$1
    congelar "$1"
    if c=$(conexiones "$2") && [ "$c" = 0 ] && n=$(a_medias DE_ANTES "$3") && [ "$n" = 0 ]; then
      decir "$1 congelado, sin pagos HTTP ni envíos a medias"
      return 0
    fi
    descongelar "$1"
    CONGELADO=''
    sleep 2
  done
  descongelar "$1"
  parar "$1 no termina sus envíos. La web no se corta. Repita la misma orden enseguida"
}
# Los acuses son por ID de entrega, no por pedido: un reenvío explícito es otro trabajo.
regalos_comprobar() { # predicado, diagnóstico
  local n
  n=$(sql "SELECT count(*) FROM gift_card_deliveries d WHERE $1 (
      SELECT 1 FROM gift_card_events e WHERE e.order_id=d.order_id AND e.type='delivery_step'
        AND split_part(e.actor, ':', 1)=d.id::text
    )" 5s) && [[ $n =~ ^[0-9]+$ ]] || { decir "no se pudo comprobar el estado de los envíos de regalos"; return 1; }
  [ "$n" = 0 ] || { decir "$n envío(s) de regalos $2"; return 1; }
}
regalos_admiten_corte() {
  # El binario sin acuses pudo enviar una parte antes de entrar en backoff.
  regalos_comprobar "d.status='retrying' AND NOT EXISTS" "en reintento sin acuses verificables"
}
regalos_admiten_volver() {
  regalos_comprobar "d.status IN ('pending','retrying') AND EXISTS" "sin finalizar tienen acuses, incluidos los reintentos futuros"
}
# Solo con nginx en verde. Para volver, un resultado previo al drenaje no
# autoriza el relevo: el definitivo aún podía persistir un acuse.
quitar_definitiva() { # [volver]
  existe "$N_AZUL" || return 0
  [ "$(estado_de "$N_AZUL")" = exited ] || parar "el ejecutor anterior no está parado"
  case $(estado_de "$N") in
    running | paused)
      congelar_limpio "$N" "$PUERTO_BE" reserva
      if [ "${1:-}" = volver ] && ! regalos_admiten_volver; then
        descongelar "$N"
        CONGELADO=''
        parar "vuelta bloqueada. La web sigue en la de paso. Deje al definitivo terminar o conciliar los envíos y repita «volver»"
      fi
      matar "$N"
      [ "$(estado_de "$N")" = exited ] || parar "el ejecutor definitivo no está parado"
      CONGELADO=''
      ;;
    exited | created | no-existe) ;;
    *) parar "no se puede confirmar que el backend definitivo esté parado" ;;
  esac
  if [ "${1:-}" = volver ] && ! regalos_admiten_volver; then
    # El proceso ya no puede escribir, pero una operación en la base iniciada
    # antes de la pausa pudo terminar. No borrar el contenedor compatible.
    guardar ETAPA verde-solo
    if existe "$N"; then
      revivir "$N"
      parar "vuelta bloqueada. La web sigue en la de paso y el definitivo vuelve a enviar. Resuelva la causa y repita «volver»"
    fi
    parar "vuelta bloqueada. La web sigue en la de paso. Reanude el ejecutor compatible con «publicar»"
  fi
  descartar "$N"
}
# El bot calla dos horas si cree que ha escrito una persona. Un mensaje automático que sale por una
# versión y cuyo eco llega a la otra parece escrito a mano.
hora_base() { sql "SELECT to_char(now(), 'YYYY-MM-DD HH24:MI:SS')"; }
revisar_pausas() { # hora desde la que mirar
  local callados n
  sleep 3
  callados="restaurant_id=$RESTAURANTE AND bot_paused_until > now() AND user_phone IN (SELECT m.user_phone FROM whatsapp_message_logs m WHERE m.source='manual_whatsapp' AND m.restaurant_id=$RESTAURANTE AND m.created_at >= '$1'
    AND (m.content LIKE '¡Gracias por tu compra en %' OR EXISTS (SELECT 1 FROM whatsapp_message_logs a WHERE a.restaurant_id=m.restaurant_id AND a.user_phone=m.user_phone AND a.direction='outbound'
      AND a.source<>'manual_whatsapp' AND a.created_at BETWEEN m.created_at - interval '30 seconds' AND m.created_at + interval '30 seconds')))"
  n=$(sql "SELECT count(*) FROM whatsapp_bot_sessions WHERE $callados")
  decir "chats en los que el bot se ha callado por error durante el cambio: $n"
  [ "$n" != 0 ] || return 0
  confirmar "Va a volver a activar el bot en esos chats." REACTIVAR-BOT
  escribir_sql "UPDATE whatsapp_bot_sessions SET bot_paused_until=NULL WHERE $callados"
}

# --- nginx -----------------------------------------------------------------------------------
puertos_actuales() { sed -nE 's/^upstream nvc_(web|panel) .*127\.0\.0\.1:([0-9]+);.*/\2/p' "$UPSTREAMS" | paste -sd' '; }
exigir_nginx_con_nombres() {
  [ "$(grep -cE '^[^#]*proxy_pass http://nvc_web;' "$VHOST_WEB")" = 1 ] || parar "$VHOST_WEB no usa el nombre nvc_web. Vea «nginx» en deploy/DEPLOY-PROD.md"
  [ "$(grep -cE '^[^#]*proxy_pass http://nvc_web;' "$VHOST_BO")" = 1 ] || parar "$VHOST_BO no usa el nombre nvc_web para el bot"
  [ "$(grep -cE '^[^#]*proxy_pass http://nvc_panel;' "$VHOST_BO")" = 1 ] || parar "$VHOST_BO no usa el nombre nvc_panel"
  ! grep -qE '^[^#]*proxy_pass http://127' "$VHOST_WEB" "$VHOST_BO" || parar "queda algún proxy_pass con un puerto fijo"
  [ "$(puertos_actuales)" = "$PUERTO_BE $PUERTO_BO" ] || parar "$UPSTREAMS no apunta a los puertos $PUERTO_BE y $PUERTO_BO"
  decir "nginx: web en $PUERTO_BE y panel en $PUERTO_BO"
}
obreros() { pgrep -P "$(cat "$NGINX_PID")" -a | grep 'worker process' | grep -v 'shutting down' | cut -d' ' -f1 | sort; }
# Recarga y comprueba que los procesos antiguos de nginx ya no aceptan conexiones.
recargar_nginx() {
  local antes i
  antes=$(obreros)
  raiz nginx -s reload 2>/dev/null || return 1
  for ((i = 0; i < 60; i++)); do
    [ -n "$(comm -12 <(echo "$antes") <(obreros))" ] || return 0
    sleep 0.05
  done
  return 1
}
poner_fichero() { # origen destino
  raiz install -m 644 -o root -g root "$1" "$2.nvc-nuevo" && raiz mv "$2.nvc-nuevo" "$2"
}
probar_nginx() { raiz nginx -t >"$SEC/nginx-t" 2>&1 || { grep -E 'emerg|failed' "$SEC/nginx-t"; return 1; }; }
por_nginx() { curl -sk -m 10 "${ORIGEN[@]}" -o /dev/null -w '%{http_code}' "$1" || true; }
nginx_responde() {
  local i u c
  for u in "$W/healthz" "$W/reservas" "$PANEL/login"; do
    for ((i = 0; i < 3; i++)); do
      c=$(por_nginx "$u")
      [ "$c" = 200 ] || { decir "$u responde $c"; return 1; }
    done
  done
}
# Comprueba a qué versión van los clientes. Si se cortó a mitad de un cambio, el fichero puede estar
# escrito y nginx seguir con el anterior: se recarga antes de parar nada.
nginx_en() { # «puerto_web puerto_panel»
  [ "$(puertos_actuales)" = "$1" ] && probar_nginx && recargar_nginx && nginx_responde
}
# Cambia de versión. Si algo no responde, vuelve solo a la que había.
conmutar() { # puerto_web puerto_panel
  esperar_puerto "$1" /healthz 5 && esperar_puerto "$2" /login 5 || { decir "la versión de destino no responde: no se toca nginx"; return 1; }
  cp "$UPSTREAMS" "$ESTADO/upstreams-previo.conf"
  sed -E "s/^(upstream nvc_web .*127\.0\.0\.1:)[0-9]+/\1$1/; s/^(upstream nvc_panel .*127\.0\.0\.1:)[0-9]+/\1$2/" "$AQUI/../nginx/nvc-upstreams.conf" >"$SEC/upstreams.conf"
  if poner_fichero "$SEC/upstreams.conf" "$UPSTREAMS" && probar_nginx && recargar_nginx && nginx_responde; then
    decir "nginx envía la web al puerto $1 y el panel al $2"
    # Hasta la recarga, los mensajes del bot aún llegaban a la versión que se retira.
    guardar T_CAMBIO "$(hora_base)"
    return 0
  fi
  poner_fichero "$ESTADO/upstreams-previo.conf" "$UPSTREAMS"
  if probar_nginx && recargar_nginx; then decir "nginx ha vuelto a la versión que tenía"; else decir "nginx sigue con la configuración que tenía cargada"; fi
  return 1
}

# --- la web ------------------------------------------------------------------------------------
# Leer el mapa del sitio, un plato o un vino puede escribir direcciones en la base. Una versión que
# aún no atiende a clientes no recibe esas peticiones: antes del cambio se miran los ficheros de la
# imagen, y las direcciones se piden después.
local_de() { curl -s -m 25 -o /dev/null -w '%{http_code}' "${COMO_NGINX[@]}" "http://127.0.0.1:$1$2" || true; }
menus_de() { # puerto fichero
  curl -fsS -m 25 "${COMO_NGINX[@]}" "http://127.0.0.1:$1/api/menus/sidebar" >"$2" && jq -e '.menus | length > 0' "$2" >/dev/null
}
paginas_menus() { jq -r '.menus[] | .seo_slug // empty | "/menu/\(.)", "/en/menu/\(.)"' "$1"; }
mapa_de() { # puerto fichero
  curl -fsS -m 25 "${COMO_NGINX[@]}" "http://127.0.0.1:$1/sitemap.xml" | grep -oE '<loc>[^<]+</loc>' | sed -E 's/<[^>]+>//g; s|^https?://[^/]*||' | sort -u >"$2" && [ -s "$2" ]
}
# La versión nueva tiene que responder lo mismo que la que atiende ahora.
misma_web() { # puerto_nuevo puerto_actual
  local r a n
  menus_de "$2" "$SEC/menus-actual" && menus_de "$1" "$SEC/menus-nuevo" || { decir "no se puede leer el catálogo de menús"; return 1; }
  cmp -s <(jq -c '[.menus[].id] | sort' "$SEC/menus-actual") <(jq -c '[.menus[].id] | sort' "$SEC/menus-nuevo") || { decir "no hay los mismos menús en los puertos $1 y $2"; return 1; }
  cmp -s <(jq -c '[.menus[] | [.id, .completo]] | sort' "$SEC/menus-actual") <(jq -c '[.menus[] | [.id, .completo]] | sort' "$SEC/menus-nuevo") ||
    decir "AVISO: la versión nueva no marca como COMPLETO los mismos menús. Compruebe que es lo que se quiere"
  for r in / /reservas /en/reservas $(paginas_menus "$SEC/menus-actual"); do
    a=$(local_de "$2" "$r") n=$(local_de "$1" "$r")
    [ "$a" = "$n" ] || { decir "$r responde $n en la versión nueva y $a en la actual"; return 1; }
  done
  [ "$(local_de "$1" /reservas)" = 200 ] || { decir "/reservas no responde 200"; return 1; }
  decir "puerto $1: mismos menús y mismas respuestas que el puerto $2"
}
# Todas las direcciones del mapa de ahora y las del mapa anterior, directo al puerto: nginx limita
# las peticiones por visitante. Una dirección anterior puede redirigir, pero no perderse.
revisar_mapa() { # puerto
  local mal
  mapa_de "$1" "$SEC/mapa" || { decir "no se puede leer el mapa del sitio"; return 1; }
  sort -u "$SEC/mapa" "$ESTADO/mapa-antes" | xargs -d '\n' -P 4 -I{} curl -s -m 25 -o /dev/null -w '%{http_code} {}\n' "${COMO_NGINX[@]}" "http://127.0.0.1:$1{}" >"$SEC/codigos" || true
  sed 's/^/200 /' "$SEC/mapa" | sort >"$SEC/deben"
  mal=$(comm -13 <(sort "$SEC/codigos") "$SEC/deben" | cut -d' ' -f2-)
  [ -z "$mal" ] || { decir "$(wc -l <<<"$mal") direcciones del mapa no responden 200:"; sed 5q <<<"$mal"; return 1; }
  mal=$(grep -vE '^(200|301|308) ' "$SEC/codigos" || true)
  [ -z "$mal" ] || { decir "$(wc -l <<<"$mal") direcciones estaban en el mapa y se han perdido:"; sed 5q <<<"$mal"; return 1; }
  decir "$(wc -l <"$SEC/mapa") direcciones del mapa del sitio responden 200 y no se ha perdido ninguna"
}
panel_bien() { # puerto_panel: abre la entrada y habla con su backend
  local c
  esperar_puerto "$1" /login 60 || return 1
  c=$(curl -s -m 10 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$1/api/admin/me" || true)
  [ "$c" = 401 ] || { decir "el panel no habla con su backend (responde $c)"; return 1; }
}

# --- imágenes --------------------------------------------------------------------------------------
commit_de() { dk image inspect "$1" --format '{{index .Config.Labels "org.opencontainers.image.revision"}} {{index .Config.Labels "nvc.web"}}' 2>/dev/null | sed 's/<no value>//g' || true; }
construir() { # nombre registro orden...
  local nombre=$1 registro=$ESTADO/$2
  shift 2
  decir "construyendo $nombre; registro en $registro"
  "$@" >"$registro" 2>&1 || {
    tail -20 "$registro"
    parar "ha fallado el build de $nombre. Producción sigue igual"
  }
}
exportar() { # repositorio commit destino
  git -C "$ROOT/$1" fetch --quiet origin && mkdir -p "$3" && git -C "$ROOT/$1" archive "$2" | tar -x -C "$3" || parar "no se han podido preparar los ficheros de $1"
}
paginas_de() { # imagen fichero: qué direcciones de «direcciones» tienen página en la imagen
  # shellcheck disable=SC2016
  dk run -i --rm --entrypoint sh "$1" -c 'cd /app/static || exit 1; while IFS= read -r p; do [ ! -s ".$p/index.html" ] || printf "%s\n" "$p"; done' <"$SEC/direcciones" | sort >"$2" ||
    parar "no se pueden leer las páginas de la imagen"
}
revisar_imagen_web() { # imagen imagen_en_marcha
  local t b falta
  for t in "${TEXTOS_BE[@]}"; do dk run --rm --entrypoint grep "$1" -qF "$t" /app/backend || parar "la imagen del backend no contiene «$t»"; done
  for b in "${BINARIOS[@]}"; do dk run --rm --entrypoint sh "$1" -c "command -v $b" >/dev/null || parar "la imagen del backend no lleva $b"; done
  for b in "${BINARIOS_NO[@]}"; do ! dk run --rm --entrypoint sh "$1" -c "command -v $b" >/dev/null || parar "la imagen del backend lleva $b y no debe"; done
  # shellcheck disable=SC2016
  dk run --rm --entrypoint sh "$1" -c 'cd /app/static || exit 1
    for f in index.html special-menu-shell.es.html special-menu-shell.en.html seo-routes.json sitemap.xml reservas/index.html en/reservas/index.html; do [ -s "$f" ] || { echo "falta $f"; exit 1; }; done
    for a in $(grep -oE "/assets/[A-Za-z0-9_.-]+[.](js|css)" index.html | sort -u); do [ -s ".$a" ] || { echo "falta $a"; exit 1; }; done' || parar "la web de la imagen no está completa"
  menus_de "$PUERTO_BE" "$SEC/menus" || parar "no se puede leer el catálogo de menús"
  { cat "$ESTADO/mapa-antes"; paginas_menus "$SEC/menus"; } | sort -u >"$SEC/direcciones"
  paginas_de "$1" "$SEC/nuevas"
  paginas_de "$2" "$SEC/viejas"
  falta=$(comm -13 "$SEC/nuevas" "$SEC/viejas")
  decir "páginas en la imagen nueva: $(wc -l <"$SEC/nuevas"); en la que está en marcha: $(wc -l <"$SEC/viejas")"
  [ -z "$falta" ] || {
    sed 's/^/   falta /; 10q' <<<"$falta"
    confirmar "$(wc -l <<<"$falta") páginas publicadas hoy no están en la imagen nueva." FALTAN
  }
}
revisar_imagen_panel() { # imagen
  local t
  for t in "${TEXTOS_BO[@]}"; do dk run --rm --entrypoint grep "$1" -rqF "$t" /app/dist || parar "la imagen del panel no contiene «$t»"; done
}
