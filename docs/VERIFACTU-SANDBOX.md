# VERI*FACTU: entorno de pruebas de la AEAT

Coordination ids: `verifactu_aeat_sandbox_v1` (un emisor por variables de entorno) y `verifactu_multitenant_v1` (varios clientes, ver "Varios clientes").

## Qué hay

- `internal/verifactu/`: cliente del servicio web VERI*FACTU de la AEAT.
  - `config.go`: lee las variables `VERIFACTU_*` y elige el endpoint (pruebas por defecto).
  - `cert.go`: carga el certificado `.p12/.pfx` (también los cifrados con AES de FNMT y de los navegadores) para TLS mutuo.
  - `record.go`: `RegistroAlta` con la huella SHA-256 encadenada que pide la AEAT y la URL del QR (`ValidarQR`).
  - `soap.go`: sobre SOAP `RegFactuSistemaFacturacion` y lectura de la respuesta (`EstadoEnvio`, `CSV`, `RespuestaLinea`, SOAP faults).
  - `client.go`: envío por HTTPS con el certificado (`NewClient` desde fichero, `NewClientWithCertificate` desde memoria).
  - `tenant.go`: modelo multi-cliente: `Platform` (empresa de software), `Tenant`, modos de envío, autorización de colaborador social.
  - `declaration.go`: declaración responsable del productor (art. 15.1 Orden HAC/1177/2024).
- `internal/api/backoffice_verifactu.go` y `verifactu_tenant_store.go`: API del backoffice por cliente y su almacenamiento.
- `internal/db/migrations/216_verifactu_tenants.sql`: configuración por cliente, autorizaciones y cadena de huellas.
- `cmd/verifactu-sandbox/`: herramienta de línea de comandos que solo funciona contra el entorno de pruebas.
- `scripts/verifactu-install-cert.sh`: instala el certificado y su contraseña fuera del repositorio.
- `.env.verifactu.example`: plantilla de variables, sin valores reales.

Todavía no hay envío automático desde el TPV. `pos_fiscal_documents`, en `backoffice_pos_fiscal.go`, sigue guardando su propia cadena interna con `is_certified=0`. Para conectarlo hace falta una tarea aparte, que se describe en "Pendiente".

## Endpoints

| Entorno | Certificado | URL |
|---|---|---|
| Pruebas | personal o de representante | `https://prewww1.aeat.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP` |
| Pruebas | sello (`VERIFACTU_SEAL_CERT=true`) | `https://prewww10.aeat.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP` |
| Producción | personal o de representante | `https://www1.agenciatributaria.gob.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP` |
| Producción | sello | `https://www10.agenciatributaria.gob.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP` |

URL del QR en pruebas: `https://prewww2.aeat.es/wlpl/TIKE-CONT/ValidarQR`. En producción: `https://www2.agenciatributaria.gob.es/wlpl/TIKE-CONT/ValidarQR`.

`VERIFACTU_ENDPOINT_URL` permite usar otra URL si la AEAT cambia la suya.

## Instalación (rama de desarrollo)

Requisitos: Go 1.26 y un certificado electrónico válido (`.p12` o `.pfx` con clave privada) del obligado tributario o de alguien autorizado a presentar en su nombre.

```bash
cd backend
# 1. Certificado y contraseña en ~/.config/villacarmen/verifactu (permisos 600).
#    La contraseña se pide por teclado y no se muestra.
scripts/verifactu-install-cert.sh /ruta/al/certificado.p12

# 2. Rellena NIF y razón social del obligado tributario.
$EDITOR ~/.config/villacarmen/verifactu/verifactu.env

# 3. Comprueba la configuración y el certificado (no se conecta a la red).
go run ./cmd/verifactu-sandbox check

# 4. (Opcional) Muestra el XML que se enviaría.
go run ./cmd/verifactu-sandbox dry-run

# 5. Envía una factura simplificada de prueba (10,00 + 10 % IVA) a la AEAT de pruebas.
go run ./cmd/verifactu-sandbox send-test
```

Si todo va bien, `send-test` muestra `EstadoEnvio: Correcto`, el `CSV`, una línea `Correcto` o `AceptadoConErrores` y la URL del QR. La huella del registro queda guardada en `~/.config/villacarmen/verifactu/sandbox-state.json`, y el siguiente `send-test` se encadena con ella (`RegistroAnterior`). Entre dos envíos hay que esperar los segundos que indique `TiempoEsperaEnvio`, normalmente 60.

Con `VERIFACTU_DEBUG=1` se imprime la respuesta en bruto si hay un error. La respuesta no contiene secretos.

## Errores habituales

- `AEAT answered with an HTML page (Agencia Tributaria: 403)`: no se envió ningún certificado.
- `... (Agencia Tributaria: 401)`: la AEAT no reconoce el certificado. Puede ser autofirmado, estar caducado o revocado, o ser un certificado de sello usado sin `VERIFACTU_SEAL_CERT=true`.
- `decode PKCS#12`: la contraseña es incorrecta o el fichero no contiene la clave privada. En ese caso hay que exportarlo de nuevo como `.p12`, incluyendo la clave privada.
- `warning: VERIFACTU_OBLIGADO_NIF does not match the certificate`: el titular del certificado presenta en nombre de otro NIF. Necesita apoderamiento o ser colaborador social; si no, la AEAT rechaza el registro.

## Seguridad

- El certificado, la contraseña y `verifactu.env` viven fuera del repositorio, con permisos 600. `.gitignore` ya excluye `*.p12`, `*.pfx`, `*.pem`, `*.key`, `certs/` y `.env.*`.
- La herramienta no imprime nunca la contraseña. Del certificado solo muestra el sujeto, el emisor y la fecha de caducidad.
- `cmd/verifactu-sandbox` se niega a funcionar con `VERIFACTU_ENV=production`.

## Varios clientes (modelo mixto, como Holded)

Cada cliente (restaurante, `restaurant_id`) tiene su fila en `verifactu_tenant_config` y elige cómo llegan sus registros a la AEAT:

| Modo | Certificado TLS | Requisito |
|---|---|---|
| `client_certificate` | el del cliente, subido por él (.p12/.pfx + contraseña) | el titular es el emisor (NIF en `SERIALNUMBER`) o su representante (NIF de la entidad en `organizationIdentifier`), y el certificado está en vigor |
| `social_collaborator` | el de la empresa de software (Convenio de colaboración social), por variables de entorno | una autorización firmada por el cliente (modelo Anexo I de la Resolución de 18/12/2024) registrada y sin revocar |

```mermaid
flowchart LR
  BO[Backoffice API] --> PLAN[planVerifactuSend]
  PLAN -->|fila del cliente| TS[Platform.TenantSubmission]
  PLAN -->|sin fila, fuera de producción| ENV[VERIFACTU_* de un solo emisor]
  TS -->|client_certificate| DEC[descifrar .p12 con VERIFACTU_VAULT_KEY] --> CHK[CheckFor NIF emisor]
  TS -->|social_collaborator| AUTH[autorización Anexo I válida] --> COL[certificado de la empresa]
  CHK --> SEND[SendAlta con bloqueo de la cadena]
  COL --> SEND
  ENV --> SEND
  SEND --> AEAT[(AEAT pruebas)]
```

Reglas que aplica el código:

- `SistemaInformatico` lleva el NIF y el nombre del **productor** (`VERIFACTU_SIF_PRODUCTOR_*`), nunca los del cliente. En el modo multi-cliente el productor es obligatorio y `TipoUsoPosibleMultiOT` es `S` por defecto.
- `NumeroInstalacion` es un UUID por cliente, generado al guardar su configuración la primera vez. Es único (índice `uq_verifactu_tenant_installation`) y la API no permite cambiarlo.
- `IndicadorMultiplesOT` se calcula por usuario: `S` si el usuario que envía pertenece (`bo_user_restaurants`) a restaurantes con más de un NIF emisor configurado; `N` si solo a uno.
- `Cabecera.Representante` no se rellena. La empresa de software se identifica por el certificado TLS.
- La cadena de huellas (`RegistroAnterior`) vive en `verifactu_chain_state`, con una fila por entorno + NIF emisor + número de instalación. El envío bloquea esa fila (`SELECT … FOR UPDATE`) mientras dura, para que dos envíos simultáneos no bifurquen la cadena. La cadena solo avanza si la AEAT acepta el registro, y se respeta `TiempoEsperaEnvio` (`next_send_after`, la API responde 429).
- Si cambia el NIF del emisor, la cadena empieza de cero para el nuevo NIF, y el certificado y la autorización dejan de valer hasta que se vuelvan a subir o registrar.

### Secretos

- `VERIFACTU_VAULT_KEY`: clave maestra (variable de entorno del servidor, 32 bytes aleatorios o más). Cifra con AES-256-GCM el `.p12` y su contraseña de cada cliente, ligados a su `restaurant_id` (AAD), en `cert_encrypted`. Es una clave propia, distinta de `BACKOFFICE_VAULT_KEY` y `VAULT_TOKEN`. Si se pierde, los clientes tienen que volver a subir su certificado.
- En claro solo se guardan los metadatos públicos: sujeto, emisor, NIF del titular y de la entidad, sello sí/no, validez y huella SHA-256 del certificado.
- Certificado de colaborador: `VERIFACTU_COLABORADOR_CERT_P12_PATH` y `VERIFACTU_COLABORADOR_CERT_P12_PASSWORD_FILE`, igual que el certificado actual (fichero fuera del repo con permisos 600). `VERIFACTU_COLABORADOR_NIF` toma por defecto el NIF del productor, y el certificado tiene que ser de ese NIF. `VERIFACTU_COLABORADOR_SEAL_CERT=true` si es de sello.
- Ni el certificado ni la contraseña salen en respuestas ni en logs.

### Autorización de colaborador social

Se registra con `POST /api/admin/verifactu/collaborator-authorization`. Se guarda la fecha de firma, quién firma (nombre, NIF y si es el titular o su representante), el método de firma (`otp_sms`, `electronic_signature` o `handwritten`), la evidencia (id de la transacción OTP, teléfono enmascarado, IP y hora, o el informe de validación de la firma) y el SHA-256 del documento firmado, más una referencia opcional a dónde está guardado ese documento. Un "acepto las condiciones" no se admite como firma. Registrar una nueva revoca la anterior, y las revocadas se conservan como evidencia.

### Declaración responsable

`GET /api/verifactu/declaracion-responsable` (público, `?format=text` para texto plano) muestra los puntos a)–l) del art. 15.1 de la Orden HAC/1177/2024 con los datos de configuración: `VERIFACTU_SIF_*`, `VERIFACTU_SIF_PRODUCTOR_DIRECCION`, `VERIFACTU_SIF_COMPONENTES`, `VERIFACTU_SIF_TIPOS_FIRMA`, `VERIFACTU_DR_LUGAR` y `VERIFACTU_DR_FECHA`. `missing` lista los puntos que aún están vacíos.

### Probar el camino multi-cliente con la CLI

Los comandos `tenant-*` usan `Platform.TenantSubmission`, el mismo código que la API. El cliente es el emisor de `VERIFACTU_OBLIGADO_*`. El certificado de `VERIFACTU_CERT_P12_PATH` se lee en memoria igual que una subida, y el cliente recibe su propio `NumeroInstalacion` y su propia cadena, que se guardan en `tenant-state.json`.

```bash
# Modo certificado del cliente (el productor tiene que estar definido).
VERIFACTU_SIF_PRODUCTOR_NIF=<NIF> VERIFACTU_SIF_PRODUCTOR_NOMBRE="<NOMBRE>" \
  go run ./cmd/verifactu-sandbox tenant-send-test

# Modo colaborador: valida la autorización y los datos sin enviar mientras no
# haya certificado de la empresa.
VERIFACTU_TENANT_MODE=social_collaborator VERIFACTU_TENANT_AUTHORIZATION_FILE=autorizacion.json \
  go run ./cmd/verifactu-sandbox tenant-check
```

`autorizacion.json` tiene los mismos campos que el cuerpo de la API (`signerName`, `signerNif`, `signerCapacity`, `signatureMethod`, `evidence`, `documentSha256`, `signedAt`, `issuerNif`, `collaboratorNif`, `model`).

### Respaldo de desarrollo

Si el restaurante activo no tiene configuración y el servidor no está en producción (`APP_ENV`/`ENV`), `test-send` usa el emisor único de las variables `VERIFACTU_*`, como antes. `check`, `dry-run` y `send-test` de la CLI siguen igual.

## Pendiente (fuera de esta tarea)

1. Al emitir en el TPV, generar el `RegistroAlta` desde `pos_fiscal_documents`, con la misma serie y número, usando la huella AEAT en vez del hash interno. Después, enviarlo en segundo plano respetando `TiempoEsperaEnvio`, guardar el `CSV` y el estado en `filed_at` y `external_id`, y marcar `is_certified`.
2. `RegistroAnulacion` y las facturas rectificativas (`R5` para simplificadas).
3. Imprimir en el ticket el QR (`verifactu.QRURL`) y la leyenda "VERI*FACTU".
4. Antes de pasar a producción: rellenar los datos de la declaración responsable (`missing` vacío), firmar el convenio de colaboración social y configurar el certificado de la empresa, y permitir `environment=production` por cliente con una protección explícita.
5. UI del backoffice para la configuración VERI*FACTU (configuración, subida del certificado, autorización con firma OTP o electrónica, envío de prueba). La API ya existe.
