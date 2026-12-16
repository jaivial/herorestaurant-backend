# VERI*FACTU: entorno de pruebas de la AEAT

Coordination id: `verifactu_aeat_sandbox_v1`

## Qué hay

- `internal/verifactu/`: cliente del servicio web VERI*FACTU de la AEAT.
  - `config.go`: lee las variables `VERIFACTU_*` y elige el endpoint (pruebas por defecto).
  - `cert.go`: carga el certificado `.p12/.pfx` (también los cifrados con AES de FNMT y de los navegadores) para TLS mutuo.
  - `record.go`: `RegistroAlta` con la huella SHA-256 encadenada que pide la AEAT y la URL del QR (`ValidarQR`).
  - `soap.go`: sobre SOAP `RegFactuSistemaFacturacion` y lectura de la respuesta (`EstadoEnvio`, `CSV`, `RespuestaLinea`, SOAP faults).
  - `client.go`: envío por HTTPS con el certificado.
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

## Pendiente (fuera de esta tarea)

1. Al emitir en el TPV, generar el `RegistroAlta` desde `pos_fiscal_documents`, con la misma serie y número, usando la huella AEAT en vez del hash interno. Después, enviarlo en segundo plano respetando `TiempoEsperaEnvio`, guardar el `CSV` y el estado en `filed_at` y `external_id`, y marcar `is_certified`.
2. `RegistroAnulacion` y las facturas rectificativas (`R5` para simplificadas).
3. Imprimir en el ticket el QR (`verifactu.QRURL`) y la leyenda "VERI*FACTU".
4. Antes de pasar a producción: declaración responsable del productor del software (art. 13 RD 1007/2023) y certificado de sello o de representante en el servidor.
