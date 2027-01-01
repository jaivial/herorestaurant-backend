# shellcheck shell=bash disable=SC2034
# Datos fijos de producción para publicar sin cortes. No contiene secretos.
ROOT=${NVC_MULTI_REPO:-/var/www/newvillacarmen}
BASE=$HOME/nvc-publicaciones
COPIAS=$HOME/backups
# Rotar o añadir variables del backend: cada CLAVE=VALOR sustituye a la del contenedor en marcha.
OVERRIDES=${NVC_ENV_OVERRIDES:-$ROOT/.env.backend-overrides}

N=newvillacarmen-backend-prod
P=newvillacarmen-backoffice-prod
IMG_BE=newvillacarmen-prod-backend
IMG_BO=newvillacarmen-prod-backoffice
PG=newvillacarmen-pg-prod
PGDB=newvillacarmen_business
RESTAURANTE=1

WEB_HOST=www.alqueriavillacarmen.com
PANEL_HOST=backoffice.alqueriavillacarmen.com

# Los puertos de siempre y los de la versión de paso («verde»).
PUERTO_BE=8080
PUERTO_BO=3011
VERDE_BE=18380
VERDE_BO=18311

NGINX_PID=/run/nginx.pid
UPSTREAMS=/etc/nginx/conf.d/nvc-upstreams.conf
VHOST_WEB=/etc/nginx/sites-available/alqueriavillacarmen.conf
VHOST_BO=/etc/nginx/sites-available/backoffice.alqueriavillacarmen.conf

# Textos que la imagen tiene que llevar. En el backend son mensajes de error de los guards, no
# nombres de funciones: un cambio de nombre no puede borrarlos.
TEXTOS_BE=(
  "operaciones sobre la cuenta de la sesion"
  "gestion de cuentas del panel"
  "es una operacion de gestion de cuentas"
  "el renderizador de documentos (WeasyPrint) no est"
)
TEXTOS_BO=("Conversaciones privilegiadas" "privileged-contacts")
BINARIOS=(weasyprint pdftoppm)
# En este servidor no se ejecuta un navegador.
BINARIOS_NO=(chromium chromium-browser google-chrome)

LIBRE_RAIZ_GB=20
LIBRE_TMP_GB=10
MEMORIA_LIBRE_GB=10
CONEXIONES_LIBRES=40
# Una reserva tarda segundos y el aviso de WhatsApp, 60 s como mucho. Lo que quede después son
# pantallas del panel o chats abiertos, que se reconectan solos.
ESPERA_WEB_VIEJA=90
ESPERA_PANEL_VIEJO=45
MARGEN_TAREAS=20
# Al arrancar, el backend vuelve a contestar los mensajes del bot sin cerrar con más de 15 s: ha de
# arrancar antes.
ARRANQUE_MAX=10
# Fallos que se le toleran al vigilante antes de parar.
FALLOS_MAX=3
