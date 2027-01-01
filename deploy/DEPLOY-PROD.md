# Deploy producción Docker — newvillacarmen

Estado: **runbook canonical**. El stack dev (`docker-compose.dev.yml` en la raíz
del host) queda retirado de este host una vez ejecutado el cutover.

## Arquitectura final

```
Internet → nginx :443 alqueriavillacarmen.com → nvc_web (127.0.0.1:8080)
              └─ contenedor backend Go (network host)
                 · SPA preact compilada (STATIC_DIR=/app/static, dist embebida en imagen)
                 · /api/* (públicos + admin legacy)
                 · endpoints legacy raíz (confirm_reservation.php, cancel_reservation.php, ...)

Internet → nginx :443 backoffice.alqueriavillacarmen.com (cert Let's Encrypt)
              ├─ /bot/  → nvc_web (127.0.0.1:8080)     (webhooks Evolution)
              └─ resto  → nvc_panel (127.0.0.1:3011)   (contenedor backoffice SSR prod)
                 · SSR vike + proxy interno /api/admin → BACKEND_ORIGIN (:8080)
                 · WS fichaje (/api/admin/fichaje/ws)

backend Go → PostgreSQL (contenedor newvillacarmen-pg-prod, DB newvillacarmen_business)
           → Evolution API self-hosted (https://eai.jaimedigitalstudio.com,
             credenciales por instancia en DB + EVOLUTION_WEBHOOK_SECRET)

DNS (Bunny): backoffice.alqueriavillacarmen.com A → 65.109.100.94
```

- PHP-FPM deja de servir alqueriavillacarmen.com (full cutover). El webroot
  legacy `/var/www/alqueriavillacarmen` NO se toca (rollback).
- Media sigue saliendo de `villacarmenmedia.b-cdn.net` (sin cambios).
- Evolution API (mismo host) no se toca; solo cambia la webhook URL pública.

## Ficheros de este cambio (repo herorestaurant-backend)

| Fichero | Qué es |
|---|---|
| `Dockerfile.prod` | Imagen backend: build preact dist + build Go + runtime alpine. Context = raíz multi-repo (`/var/www/newvillacarmen`). |
| `Dockerfile.prod.dockerignore` | Whitelist del context (solo backend/go.mod,go.sum,cmd,internal + preactvillacarmen/frontend). |
| `deploy/docker-compose.prod.yml` | Compose prod (`newvillacarmen-prod`): bot-pipeline y laya-heads. El backend y el backoffice solo se crean aquí en un servidor vacío. |
| `deploy/release-backend-prod.sh` | Publicar el backend y la web (y el backoffice con `--backoffice`). |
| `deploy/bluegreen/` | La herramienta que publica sin cortes; la usa también el repo del backoffice. |
| `deploy/nginx/nvc-upstreams.conf` | Puertos en uso de la web y del panel. |
| `deploy/nginx/alqueriavillacarmen.conf` | Vhost de la web (todo → `nvc_web`). |
| `deploy/nginx/backoffice.alqueriavillacarmen.conf` | Vhost del backoffice (`nvc_panel`; /bot/ → `nvc_web`). |
| `.env.prod.example` | Template de secrets del backend (copiar a `.env.prod`, sin commitear). |

Repo `backofficereact`: `Dockerfile.prod` (build vike + runtime bun),
`.env.prod.example` y `deploy/release-backoffice-prod.sh`.

## Publicar

Una sola herramienta, `deploy/bluegreen`, publica el backend (con la web), el backoffice o los dos
**sin cortes**. Es la única forma de publicar. En el servidor, con el usuario normal (sin `sudo`
delante: la contraseña la pide `sudo` a quien ejecuta), dentro de tmux y con los checkouts de
`backend` y `backoffice` al día, que es de donde salen los scripts:

```bash
tmux new -A -s publicar
cd /var/www/newvillacarmen/backend

deploy/release-backend-prod.sh COMMIT                      # backend y web
deploy/release-backend-prod.sh COMMIT --backoffice=COMMIT  # backend, web y backoffice
../backoffice/deploy/release-backoffice-prod.sh COMMIT     # solo backoffice

deploy/release-backend-prod.sh estado
deploy/release-backend-prod.sh cerrar    # al darlo todo por bueno
deploy/release-backend-prod.sh volver    # vuelta atrás, también sin cortes
```

- `COMMIT` tiene que ser la cabeza de `main`; sin él se toma la que haya. Queda fijado para toda la
  publicación. La web entra en la imagen del backend: también es la cabeza de su `main`
  (`--web=COMMIT` para fijarla).
- `--sufijo=NOMBRE` cambia el nombre de los contenedores y etiquetas de esa publicación (por
  defecto, la fecha y la hora).
- `cerrar`, `volver` y `estado` valen para cualquiera de las tres: actúan sobre la última.
- **Si se para a mitad, la web no se corta: se repite la misma orden y sigue donde estaba.** Si el
  mensaje dice «Ejecute «volver»», se ejecuta `volver`, que también se puede repetir.

| Paso | Qué hace | Palabra que pide |
|---|---|---|
| 1. Comprobar | nginx, contenedores, espacio, memoria, conexiones, campañas y migraciones. No escribe | `MIGRADO`, `SEGUIR` si hace falta |
| 2. Copiar la base | `~/backups/nvc-pre-SUFIJO-*.dump`, leída entera | `PREPARAR` (pasos 2 a 4) |
| 3. Construir | Exporta los commits, construye y revisa el contenido de las imágenes | `FALTAN` si se pierde alguna página |
| 4. Al lado | Arranca la versión nueva en 18380 y 18311, solo en `127.0.0.1`, sin envíos automáticos y sin ejecutar envíos de tarjetas | |
| 5. Cambiar | nginx pasa a la versión nueva | `CAMBIAR` |
| 6. Retirar | Comprueba que se han drenado las peticiones del backend anterior, que todavía puede enviar | |
| 7. Definitiva | Drena y para al anterior, arranca el definitivo en 8080 y 3011, y nginx vuelve a esos puertos | `DEFINITIVA` |
| 8. Comprobar | Todas las direcciones del mapa del sitio, el panel y los recordatorios | |

Los pasos 5 a 7 conviene hacerlos seguidos. Los recordatorios que queden en cola se ponen al día al
terminar. No hay que lanzar campañas ni imágenes con IA hasta el final; con una campaña enviándose,
no empieza. `REACTIVAR-BOT` aparece si el bot se ha callado por error en algún chat: hay que escribirla.

**Tarjetas regalo.** Durante `CAMBIAR` y `volver`, la versión de paso sigue aceptando pagos y reenvíos:
guarda los pedidos, tarjetas y envíos, pero no llama a los proveedores. Solo envía la versión que estaba
activa hasta terminar sus peticiones y quedar parada; la siguiente se pone al día con la cola. Si una
conexión al panel o al backend saliente no termina, el cambio se aplaza sin cerrarla ni cortar la web.
Al pasar del ejecutor anterior al definitivo también se aplaza el relevo si quedan reintentos sin
acuses verificables: el anterior pudo enviar una parte sin dejar constancia. Contraste esos envíos
con el proveedor antes de repetir `publicar`; no los fuerce ni borre acuses.

**Por qué dos cambios.** Dos backends con envíos automáticos mandarían WhatsApp repetidos. La
versión de paso arranca con `BO_DISABLE_BACKGROUND_WORKERS=1`; la definitiva solo arranca cuando la
anterior se ha parado sin peticiones ni envíos a medias.

**Solo backoffice.** El backend no se toca. Mientras el panel de 3011 se cambia, unos segundos, falla
el diseño de campañas por IA, que el backend pide a ese puerto.

**Qué se conserva.** Variables, volúmenes, red `host`, límites de memoria y CPU y política de
reinicio se copian del contenedor en marcha y se comparan después; si algo no es igual, no se
publica. Cambia una cosa a propósito: 8080 y 3011 pasan a escuchar solo en `127.0.0.1`
(`NVC_LOOPBACK_ONLY=1`), que es por donde entra nginx. El paso 1 mira 10 segundos quién entra por otra
dirección; algo que llame de tarde en tarde no se ve ahí.

**Rotar o añadir variables del backend.** Una línea `CLAVE=VALOR` por variable en
`/var/www/newvillacarmen/.env.backend-overrides` (`chmod 600`, o `NVC_ENV_OVERRIDES=ruta`) y publicar.

**Migraciones.** La herramienta **no las aplica ni comprueba que estén aplicadas**: el paso 1 solo
lista las nuevas de `docs/pgnative` e `internal/db/migrations` (estas son de MySQL; hay que aplicar
su equivalente en PostgreSQL) y pide `MIGRADO`. Se aplican a mano antes de publicar.

- Las dos versiones comparten la base durante el cambio, y `volver` deja la versión anterior con el
  esquema nuevo. Por eso solo valen cambios que la versión anterior soporte: tablas nuevas, o columnas
  nuevas que admitan `NULL` o tengan valor por defecto.
- Borrar o renombrar columnas o tablas, cambiar tipos o añadir restricciones se hace en dos
  publicaciones: primero deja de usarlo el código y, con esa versión ya cerrada, se cambia la base.
- Con una migración que la versión anterior no soporte, `volver` no sirve. Restaurar la copia del paso
  2 pierde las reservas hechas desde entonces: no es una vuelta atrás normal.

**Vigilante.** Pide la web y el panel unas 12 veces por segundo de principio a fin. Con más de 3
fallos no se pasa al paso siguiente. Registro en `~/nvc-publicaciones/SUFIJO/vigilante.log`.

**Volver atrás.** `volver` conserva reservas, pagos y migraciones, también después de `cerrar`.
No reactiva un ejecutor anterior si una entrega pendiente o en reintento conserva el acuse de algún
envío, aunque aún no venza el reintento: el binario que no conoce esos acuses volvería a enviar esa
parte. Deje al backend compatible terminar o conciliar el envío y repita `volver`. Si se detectó tras
pasar el tráfico a la versión de paso, esta sigue atendiendo y el compatible sigue enviando. No borre
acuses ni fuerce la vuelta. Si no queda un contenedor compatible que reactivar, el script conserva
la web de paso e indica reanudar `publicar` con los mismos commits. Si se interrumpió la vuelta
después de arrancar la versión anterior o cambiar el tráfico, repita `volver`: el script no vuelve
a retirar al ejecutor que ya fue repuesto.

**Primera vez tras el 31 de diciembre de 2026.** Aquella se hizo con scripts de un solo uso. Tiene que
estar cerrada (`./6-cerrar.sh`); si no, el paso 1 para porque hay dos versiones en marcha. Pedirá
`MIGRADO`, porque esas imágenes no llevan apuntado su commit. Desde la primera publicación con esta
herramienta no se usan aquellos scripts, tampoco su `F-volver.sh`: moverían contenedores que ya no son
los suyos.

**Qué queda.** Los contenedores de siempre en marcha; parados, `…-azul-SUFIJO` (la versión anterior)
y `…-verde-SUFIJO`; imágenes `:SUFIJO` y `:pre-SUFIJO`; y `:privileged`, que es siempre la publicada.
`cerrar` lista los contenedores parados: los de publicaciones anteriores se pueden borrar.

### nginx

Los sitios usan los nombres `nvc_web` y `nvc_panel`, que define
`/etc/nginx/conf.d/nvc-upstreams.conf`. Publicar solo reescribe ese fichero, tras `nginx -t`; si algo
falla, repone el que había. En un servidor nuevo se instala junto con los sitios (paso 5 de abajo).

## Primera instalación en un servidor vacío (orden estricto)

Solo para montar el servidor desde cero. Con la web en marcha se usa «Publicar».

1. **PRs mergeados** (backend + backoffice) y `main` actualizado en el host:
   ```bash
   cd /var/www/newvillacarmen/backend && git checkout main && git pull --ff-only
   cd /var/www/newvillacarmen/backoffice && git checkout main && git pull --ff-only
   ```
2. **Env files de prod** en el host (valores reales; ver `.env.prod.example`
   de cada repo como checklist):
   - `/var/www/newvillacarmen/backend/.env.prod`
   - `/var/www/newvillacarmen/backoffice/.env.prod`
   - `chmod 600`; nunca commitear.
3. **Bunny DNS** (API, credenciales por env `BUNNY_API_KEY` root-only):
   ```bash
   export BUNNY_API_KEY=<account api key>   # rotar la que se expuso en chat
   curl -sS -H "AccessKey: $BUNNY_API_KEY" https://api.bunny.net/dnszone | jq '.Items[] | {Id,Domain}'
   # crear registro (si la zona existe):
   curl -sS -X POST -H "AccessKey: $BUNNY_API_KEY" -H 'Content-Type: application/json' \
     https://api.bunny.net/dnszone/<ZONE_ID>/records \
     -d '{"Type":0,"Name":"backoffice","TTL":300,"Value":"65.109.100.94"}'
   dig +short backoffice.alqueriavillacarmen.com   # → 65.109.100.94
   ```
   Si la zona DNS no existe en Bunny → crearla y cambiar NS en el registrador
   (paso manual) antes del cert.
4. **Certs** (tras propagación DNS). El de la web se valida por HTTP a través de Bunny, en
   `/.well-known/acme-challenge/` (`root /var/www/certbot`), y vive en
   `/etc/letsencrypt/live/alqueriavillacarmen.com-origen/`:
   ```bash
   sudo certbot --nginx -d backoffice.alqueriavillacarmen.com
   sudo certbot certonly --webroot -w /var/www/certbot --cert-name alqueriavillacarmen.com-origen \
     -d alqueriavillacarmen.com -d www.alqueriavillacarmen.com
   ```
5. **nginx**: backup del vhost legacy + instalación de los nuevos:
   ```bash
   sudo cp /etc/nginx/sites-enabled/alqueriavillacarmen.conf \
           /etc/nginx/sites-enabled/alqueriavillacarmen.conf.legacy-php.bak
   sudo cp backend/deploy/nginx/nvc-upstreams.conf /etc/nginx/conf.d/
   sudo cp backend/deploy/nginx/{alqueriavillacarmen,backoffice.alqueriavillacarmen}.conf /etc/nginx/sites-available/
   sudo ln -sf /etc/nginx/sites-available/{alqueriavillacarmen,backoffice.alqueriavillacarmen}.conf /etc/nginx/sites-enabled/
   sudo nginx -t && sudo systemctl reload nginx
   ```
6. **Swap de contenedores** (baja dev, sube prod):
   ```bash
   sudo docker compose -f /var/www/newvillacarmen/docker-compose.dev.yml down
   sudo docker compose -f /var/www/newvillacarmen/backend/deploy/docker-compose.prod.yml --profile servidor-vacio up -d --build
   ```
7. **Evolution post-deploy**: actualizar la webhook URL de las instancias a
   `https://backoffice.alqueriavillacarmen.com/bot/webhook/evolution/<secret>`
   (panel Evolution o backoffice).

## Rollback

`deploy/release-backend-prod.sh volver` (ver «Publicar»).

## Clasificador Laya del bot (`laya-heads`, `wa_bot_laya_heads_v1`)

El pipeline del bot clasifica cada mensaje con `laya-heads` (`127.0.0.1:18196`,
protocolo Jev): el encoder multilingüe de Laya congelado + cabezas lineales
entrenadas con conversaciones reales etiquetadas (`laya/train_heads.py`).
Por debajo de `JEV_CONFIDENCE_MIN` (0.7) decide el paso DSPy con el LLM.
Reentrenar: generar los datos (nunca en git), correr `train_heads.py` sobre la
imagen `base` + scikit-learn, commitear `heads.npz`/`heads.json` y
`docker compose ... up -d --build laya-heads`.

## Contexto persistente del bot WhatsApp

El backend guarda el transcript conversacional del bot en SQLite mediante `BOT_CONTEXT_SQLITE_PATH`. En Docker producción el compose monta el volumen nombrado `whatsapp-bot-context` en `/var/lib/herorestaurant`, por lo que el contexto sobrevive a recreaciones y rebuilds del contenedor. Los mensajes OTP de verificación no se guardan en este transcript. Cada campaña de WhatsApp entregada entra en el transcript del destinatario (`source=campaign`, `wa_bot_campaign_context_v1`), para que el bot entienda las respuestas a la campaña.

## VAULT_KEY — auth del API admin (`vault_key_auth_v1`)

Toda ruta `/api/admin/*` (REST + WebSocket) exige el shared secret:

```
Authorization: Bearer $VAULT_KEY      # también vale X-Vault-Key o ?vault_key=
```

Reparto del secreto (mismo valor en los dos ficheros, `chmod 600`, nunca en git):

| Quien | De dónde lo saca | Nota |
|---|---|---|
| Backend Go | `backend/.env.prod` → `VAULT_KEY` | Si está vacío, la comprobación se desactiva (dev/local). |
| Proxy SSR backoffice | `backoffice/.env.prod` → `VAULT_KEY` | Lo inyecta `server/index.ts` en `/api/admin`, en los WS admin y en `fetchSession`. |
| Data hooks SSR | heredado del proxy | Los `+data.ts` llaman al backend **directo** (`backendOrigin`), así que `server/index.ts` registra el header una vez y `api/client` lo envía en cada llamada server-side. |
| CLIs (`cmd/pos-load`) | env `VAULT_KEY` | Envían `Authorization: Bearer` si la variable está definida. |

Síntoma de desajuste: `401 {"code":"VAULT_KEY_REQUIRED"}` en cualquier página del
backoffice (p. ej. menús) aunque la sesión sea válida. Comprobación rápida:

```bash
curl -s http://127.0.0.1:8080/api/admin/me | head -1          # → VAULT_KEY_REQUIRED (esperado sin key)
docker exec newvillacarmen-backoffice-prod printenv VAULT_KEY  # debe existir y coincidir
```

## Verificación post-deploy

1. `curl -sSI http://127.0.0.1:8080/ | head -3` → 200 SPA index.
2. `curl -sSI http://127.0.0.1:3011/login | head -3` → 200 SSR login.
3. `https://alqueriavillacarmen.com/` → home preact; `/api/menu/vinos` con
   `If-None-Match` → 304 (ETag).
4. Link email viejo:
   `curl -sSI 'https://alqueriavillacarmen.com/confirm_reservation.php?id=1&token=x'`
   → respuesta del backend Go (no 404 nginx).
5. `https://backoffice.alqueriavillacarmen.com/login` → cookie `bo_session`
   Secure; WS fichaje conecta; subida de imagen OK (50m body).
6. Webhook Evolution: POST test `/bot/webhook/evolution/<secret>` → 200.
7. Emails invitación/reset con links `https://backoffice.alqueriavillacarmen.com/...`.
8. SSR con sesión válida: `/app/comida/menus` renderiza los menús en el HTML
   inicial y no contiene `"error":"Unauthorized"`.

## Riesgos conocidos (aceptados)

- Páginas solo-PHP (`ad_*.php`, `/emailAdvertising/`) dejan de responder.
  Contingencia: location nginx específica → PHP-FPM para las que hagan falta.
- `ADMIN_TOKEN` / `INTERNAL_API_TOKEN` vacíos en dev. En prod: tokens fuertes;
  si el JS legacy o n8n usan valores hardcodeados, reutilizarlos (grep en
  `/var/www/alqueriavillacarmen` + config n8n durante el deploy).
- Bunny API key expuesta en chat → rotar tras el deploy.
