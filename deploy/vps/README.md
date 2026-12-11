# Despliegue en un VPS Alpine (musl)

Ejemplo probado en Alpine Linux con 1 CPU y 93 MB de RAM. Ajusta rutas,
usuario y numeros a tu maquina.

## Layout

- `/opt/whatsbot/whatsbot`: binario estatico
  (target `x86_64-unknown-linux-musl`, SQLite bundled). Usuario `whatsbot`.
- `/opt/whatsbot/`: raiz de datos (`BOT_ROOT`): `assets/`, `.env` (600),
  `session.db`, `cache/`. Todo del usuario `whatsbot`.
- `/etc/init.d/whatsbot` + `/etc/conf.d/whatsbot`: servicio OpenRC con
  `supervise-daemon` (auto-reinicio) y arranque en `default`.
- `/var/log/whatsbot.log`: salida del bot; rotacion diaria via
  `/etc/periodic/daily/whatsbot-log` con crond.

## Instalacion

```sh
# En la maquina de desarrollo (compila estatico para musl):
cargo build --release --bin whatsbot --target x86_64-unknown-linux-musl

# En el VPS (Alpine):
apk add ca-certificates ffmpeg poppler-utils imagemagick tesseract-ocr         yt-dlp fastfetch sqlite-libs
adduser -S -D -h /opt/whatsbot whatsbot
install -m 750 -o whatsbot whatsbot /opt/whatsbot/whatsbot
install -m 644 deploy/vps/whatsbot.initd /etc/init.d/whatsbot
install -m 644 deploy/vps/whatsbot.confd /etc/conf.d/whatsbot
install -m 755 deploy/vps/whatsbot-log /etc/periodic/daily/whatsbot-log
# Edita OWNER_NUMBERS en /etc/conf.d/whatsbot y crea /opt/whatsbot/.env (600).
rc-update add whatsbot default
rc-service whatsbot start
```

## Operacion

```sh
rc-service whatsbot status
rc-service whatsbot restart
tail -f /var/log/whatsbot.log
```

Una sola instancia por sesion de WhatsApp: si el bot corre en el VPS, no debe
arrancarse tambien en local con la misma sesion, o WhatsApp lo desconectara.

## Compatibilidad en el VPS minimo

| Dependencia | Estado |
|---|---|
| ffmpeg / ffprobe | stickers webp y notas de voz opus |
| convert (ImageMagick) | conversion de imagenes |
| pdftotext (poppler-utils) | extraccion de texto de PDFs |
| tesseract-ocr (+eng,spa) | OCR de imagenes |
| fastfetch | addon `,fetch` |
| yt-dlp | addon `,dl` |
| whisper-cli local | inviable en 93 MB de RAM (modelo de 142 MB); usa Groq remoto |

`cordial` (transcripcion) cae a Groq cuando no hay modelo local de whisper:
solo necesita `GROQ_API_KEY` en `/opt/whatsbot/.env`.

## Medidas de referencia (VPS de 93 MB)

- Bot en vivo con WhatsApp: RSS ~14 MB, pico (`VmHWM`) ~24 MB.
- Binario musl release (LTO + strip): ~30 MB.
