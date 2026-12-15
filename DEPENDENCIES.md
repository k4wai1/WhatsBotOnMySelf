# Dependencias de WhatsBotOnMySelf

Guía para desplegar el bot desde cero (Go puro) o migrarlo a otra VPS.
Los comandos se organizan en `internal/addons/`; un addon puede necesitar
binarios externos, variables de entorno, archivos locales o APIs de terceros.

## 1. Requisitos base

| Componente | Versión mínima | Uso |
|---|---|---|
| Go | 1.26 | Compilación (`go.mod` declara `go 1.26.0`) |
| SQLite | integrado | `modernc.org/sqlite` (sin CGO), `session.db` |
| pnpm | solo legado Node | El bot actual es Go; no se usa para compilar |

Build recomendado (binario estático, sirve en glibc y musl/Alpine):

```sh
CGO_ENABLED=0 go build -ldflags="-s -w" -o whatsbot ./cmd/bot
```

## 2. Binarios externos

### Críticos para multimedia

| Binario | Addons que lo usan | Instalación Alpine | Instalación Debian |
|---|---|---|---|
| `ffmpeg` | `st`, `sa`, `au`, `occ`, `cordial`, `x`, `resume`, `voz` | `apk add ffmpeg` | `apt install ffmpeg` |
| `ffprobe` | `st`, `sa`, `debug-st`, `cordial`, `x`, `resume` | incluido en `ffmpeg` | incluido en `ffmpeg` |
| `webpmux`, `dwebp` | decodificación de WebP animado en `st`/`ft` | `apk add libwebp-tools` | `apt install webp` |
| `yt-dlp` | `dl`/`yt` | `apk add yt-dlp` o `pip install -U yt-dlp` | `pip install -U yt-dlp` |
| `python3` + `pip` | auto-actualización de `yt-dlp` | `apk add python3 py3-pip` | `apt install python3 python3-pip` |

El `ffmpeg` debe tener soporte para `libwebp`, `libopus`, `libx264`
(en Alpine el paquete oficial ya los trae en builds recientes).

### Opcionales (según qué uses)

| Binario | Addon | Para qué | Alpine |
|---|---|---|---|
| `deno` o `node` | `dl`/`yt` | Runtime JS que pide YouTube en algunos formatos | `apk add deno` o `nodejs`; sobre todo en musl conviene un build musl de Deno |
| `fastfetch` | `fetch` | Genera la imagen de info del sistema | `apk add fastfetch` |
| `convert` (ImageMagick) | `ft` | Convierte stickers a PNG/GIF | `apk add imagemagick` |
| `pdftotext` (poppler) | `chat` | Extrae texto de PDFs citados | `apk add poppler-utils` |
| `edge-tts` | `voz` | TTS; instalar en venv y enlazar en PATH | `python3 -m venv /mnt/hdd/venvs/edge-tts` + `pip install edge-tts` |
| `obscura` + Chrome/Chromium | `ss` | Capturas de pantalla (`SS_OBSCURA_BIN`, `SS_CHROME_BIN`) | **Pesado**: omitir en VPS pequeños |

Rutas de Chrome que prueba `ss`: `/usr/bin/google-chrome-stable`,
`/usr/bin/google-chrome`, `/usr/bin/chromium`, `/usr/bin/chromium-browser`.

Solo en tests: `dwebp`, `webpmux`, `webpinfo`, `dd`, `true`.

## 3. Variables de entorno

Se cargan desde `<root>/.env` con `godotenv`. Ejemplo sin secretos reales:

```dotenv
BOT_ROOT=/home/buling/mi-bot
PAIR_PHONE=584120000000
GROQ_API_KEY=tu_api_key_de_ejemplo
DEEPSEEK_API_KEY=tu_api_key_de_ejemplo
OWNER_NUMBERS=584120000000
NEWS_CHANNEL_ID=120363000000000000@g.us
STICKER_PACK_NAME=Mi Pack
STICKER_PACK_PUBLISHER=Mi Canal
```

### IA y APIs

| Variable | Addons | Uso |
|---|---|---|
| `GROQ_API_KEY` | `resume`, `trans`, `cordial`, `unread` | Transcripción y resúmenes |
| `DEEPSEEK_API_KEY` | `llm`, `bal`, `unread` | Chat, saldo y análisis |
| `LLM_BASE_URL`, `LLM_API_KEY`, `LLM_MODEL` | `llm`, `help` | Endpoint alternativo de IA y regeneración de ayuda |
| `CEDULA_APP_ID`, `CEDULA_TOKEN` | `cedula` | Consulta de cédula |
| `CAT_API_KEY` | `cat` | TheCatAPI |
| `OCR_SPACE_KEY` | `ocr` | OCR de imágenes |
| `TENOR_API_KEY` | `gif`, `emoji_to_gif` | GIFs y reacciones |
| `YOU_API_KEY` | `chat` | Búsqueda web |

> Proveedor principal actual: `LLM_BASE_URL=https://op-unlimited-server.duckdns.org:7022/v1`
> (HTTPS, puerto 7022). `DEEPSEEK_API_KEY` sigue siendo el respaldo.
> `LLM_MODEL=deepseek-v4.1-flash-free`.
| `OBSCURA_MCP_TOKEN`, `OBSCURA_MCP_URL` | `chat` | MCP de Obscura |
| `PARALLEL_API_KEY`, `PARALLEL_MCP_URL` | `chat` | MCP de Parallel |
| `WEATHER_MCP_URL` | `chat` | MCP de clima |

### Bot y permisos

| Variable | Uso |
|---|---|
| `BOT_ROOT` | Raíz de datos; si falta se usa el directorio de trabajo |
| `PAIR_PHONE` | Vinculación por código (alternativa al QR) |
| `BOT_HEAVY_CONCURRENCY` | Máximo de comandos pesados simultáneos |
| `OWNER_NUMBERS`, `BOT_NUMBERS` | Dueños y números propios (grupos/moderación) |
| `NEWS_CHANNEL_ID` | Canal de `channel`/`envfoto` |
| `CHANNEL_CHART_ALL_POSTS` | Gráficas del canal |
| `MC_DEFAULT_SERVER` | Servidor por defecto de `server` |

### Stickers y audio

| Variable | Uso |
|---|---|
| `STICKER_PACK_NAME`, `SA_PACK_NAME` | Nombre del pack inyectado en EXIF |
| `STICKER_PACK_PUBLISHER`, `SA_PACK_PUBLISHER` | Publisher del EXIF |
| `SA_COOLDOWN_SEC` | Cooldown del addon `.sa` |
| `SA_COMBINED_BUDGET` | Presupuesto combinado WebP+OGG |
| `SA_WRAP_134`, `SA_AUDIO_PTT`, `SA_DEBUG_CAPTURE` | Ajustes de `.sa` |

### Descargas, TTS y capturas

| Variable | Uso |
|---|---|
| `YTDLP_BIN` | Ruta explícita a `yt-dlp` |
| `EDGE_TTS_BIN` | Ruta explícita a `edge-tts` |
| `SS_OBSCURA_BIN`, `SS_OBSCURA_TIMEOUT`, `SS_OBSCURA_STEALTH`, `SS_CHROME_BIN` | Ajustes de `.ss` |
| `HOME`, `PATH` | Resolución de binarios y cookies; `PATH` debe incluir `~/.local/bin` y `~/.deno/bin` |

## 4. Archivos y directorios

### Raíz de datos (`BOT_ROOT` o directorio de trabajo)

| Ruta | Uso |
|---|---|
| `.env` | Credenciales y ajustes |
| `assets/config.json` | Prefijos y configuración general |
| `session.db` (+ `-wal`, `-shm`) | Sesión de WhatsApp (SQLite) |
| `baileys_store_cache.json` | Caché de contactos |
| `help_cache.json` | Caché de ayuda (se regenera con `help update`) |
| `firasanscondensed-book.otf` | Fuente del mosaico de búsquedas de `dl` |
| `www.youtube.com_cookies.json` / `assets/www.youtube.com_cookies.json` | Cookies para yt-dlp (opcional, sensible) |

### `assets/`

| Ruta | Addon |
|---|---|
| `banlist.json`, `mutes.json` | `ban`, `mute` (se crean solos al guardar) |
| `reminders.json`, `recordatorios.json` (viejo, se migra) | `rem` |
| `tickets.json` | `tk` (reportes de problemas) |
| `gatos_data.json` | `gato` (se crea solo) |
| `chatHistory.json` | `chat`, `unread` |
| `add.log` | `groups_shared` |
| `fonts/HackNerdFont-Regular.ttf` | `fetch` |
| `audios/felix.mp3` | `felix` |
| `logo.svg`, `logo.png` | imágenes del bot |
| `furry/`, `img_sushi/`, `blue/`, `hopecore/` | recursos de esos addons |

### Caches y temporales

| Ruta | Uso |
|---|---|
| `cache/` | Staging de stickers (`stk_*`, `sa_*`, `in_*`, `out_*`) |
| `cache/twemoji/*.png` | Emojis de `cita` |
| `files/` | Archivos subidos por `files` |
| `statistics/` | `reacciones_config.json`, `reacciones_stats.json` |
| `assets/statistics/` | `rates_history.json`, `rates_chart.png`, `channel_state.json`, `active_groups.json`, `<chatID>_<mes>.json` |
| `$TMPDIR/ytdl`, `$TMPDIR/dl` | Descargas de `dl`/yt-dlp |
| `/tmp/whatsbot-stickers` | Workdir efímero de stickers (barrido automático) |

## 5. APIs y endpoints externos

| Addon | Endpoints |
|---|---|
| `trans`, `resume`, `cordial`, `unread` | `api.groq.com/openai/v1/audio/transcriptions` |
| `trans`, `resume`, `llm`, `help`, `bal` | `api.deepseek.com/...` (chat, balance) |
| `chat` | `ydc-index.io`, `graphql.anilist.co`, `geocoding-api.open-meteo.com`, `api.open-meteo.com`, `quickchart.io`, MCP local/remoto |
| `dl`/`x` | `api.fxtwitter.com`, `api.vxtwitter.com`, `youtu.be`, `i.ytimg.com` |
| `cat` | `api.thecatapi.com` |
| `ocr` | `api.ocr.space` |
| `cedula` | `api.cedula.com.ve` |
| `definir` | `rae-api.com`, `api.dictionaryapi.dev` |
| `tasas`, `channel` | `bcv.org.ve`, `p2p.binance.com`, `rates.airtm.io` |
| `gif`, `emoji_to_gif` | `tenor.googleapis.com` |
| `paste` | `paste.rs`, `0x0.st` |
| `acortar` | `is.gd`, `tinyurl.com` |
| `speed` | `speed.cloudflare.com` |
| `wallpaper` | `wallhaven.cc` |
| `cita` | `ui-avatars.com`, `cdn.jsdelivr.net` (twemoji) |
| `cordial` (TTS) | `translate.google.com` |
| `ss` | URL arbitraria del usuario |

Los tests usan `httptest`, no red real.

## 6. Dependencias Go

Directas de `go.mod`: `chromedp`, `disintegration/imaging`, `joho/godotenv`,
`k4wai1/tiktok-sticker-to-any`, `liyue201/goqr`, `mdp/qrterminal/v3`,
`skip2/go-qrcode`, `go.mau.fi/whatsmeow`, `golang.org/x/image`,
`golang.org/x/text`, `google.golang.org/protobuf`, `modernc.org/sqlite`.
El resto son indirectas; `go mod download` las resuelve todas.

No hay dependencias Node para compilar; `pnpm` solo aplica al bot Node histórico.

## 7. Notas para Alpine / VPS pequeños

- El binario es estático (`CGO_ENABLED=0`): funciona con musl sin `libc6-compat`.
- Alpine usa **OpenRC**, no systemd. Los servicios se definen en `/etc/init.d/`
  y se habilitan con `rc-update add <servicio> default`.
- Instalar siempre `tzdata`; sin él, `rem` usa UTC y las horas fijas salen corridas.
- Montar el disco grande (por ejemplo `/mnt/hdd`) y usar `BOT_ROOT` o el
  `WorkingDirectory` del servicio sobre ese disco:
  bots, logs, `TMPDIR` y caché de `apk`.
- zram recomendado: 3× la RAM, `zstd`, prioridad 100 (persistir en
  `/etc/local.d/zram.start` y `rc-update add local default`).
- - La VPS tiene IPv6 global (`2a11:6c7:3001:5d09::2/64`), pero `jkanime.net` sigue respondiendo 403 por IPv4 e IPv6: bloqueo por ASN, no por dirección. El CDN del vídeo sí funciona directo.
- `dl` permite hasta **2 GB** en disco (`min(2 GB, 60 % libre)`) pero solo
  envía a WhatsApp archivos de hasta **200 MB**; por encima responde con
  enlace directo para no agotar la RAM.
- `.ss` (chromedp/obscura) es incompatible con VPS de 128–256 MB; omitirlo.

### Perfiles

| Perfil | RAM / disco | Qué incluye |
|---|---|---|
| Texto mínimo | 128 MB / 1 GB | WhatsApp + comandos de texto, `qr`, `rem` |
| Sin multimedia | 256 MB / 2 GB | Lo anterior, sin stickers ni descargas |
| Completo | ≥1 GB / 10 GB | Stickers, `dl`, `ss`, IA, fuentes y cachés |

## 8. Checklist de despliegue

1. `go mod download` y `CGO_ENABLED=0 go build -ldflags="-s -w" -o whatsbot ./cmd/bot`.
2. Instalar binarios externos según los addons que actives.
3. Copiar `.env`, `assets/config.json` y el estado (`session.db`, `baileys_store_cache.json`, caches).
4. Crear usuario sin root y directorios con permisos sobre el disco de datos.
5. Registrar servicios (systemd u OpenRC) con `HOME`, `PATH` y `BOT_ROOT`/`TMPDIR`.
6. Arrancar y confirmar en logs: `✅ Enlace establecido. Motor en línea.`
7. Probar un comando de texto, un sticker y una descarga pequeña.

> No guardes secretos reales en este archivo ni en `README.md`: usa placeholders.

## 9. Estado real de la VPS Alpine `buling` (2026-12-04)

Instalados y OK: `ffmpeg`, `ffprobe`, `yt-dlp`, `deno`, `python3`, `pip3`,
`fastfetch`, `convert`, `pdftotext`, `webpmux` y `dwebp`. `edge-tts` vive en
un venv en `/mnt/hdd/venvs/edge-tts`, enlazado en `/usr/local/bin/edge-tts`.
Paquetes apk: `ffmpeg`, `yt-dlp`, `python3`, `py3-pip`, `imagemagick`, `poppler-utils`, `libwebp-tools`.

| Falta | Addon afectado | Prioridad |
|---|---|---|
| `node` | `dl`/`yt` como alternativa a Deno | Baja: `deno` ya está |
| `obscura` + Chrome/Chromium | `ss` | Omitido: muy pesado para 0.25 GB |
| `obscura` + Chrome/Chromium | `ss` | Omitido: muy pesado para 0.25 GB |

Variables presentes en ambos `.env`: `BOT_NUMBERS`, `CAT_API_KEY`,
`CEDULA_APP_ID`, `CEDULA_TOKEN`, `DEEPSEEK_API_KEY`, `GROQ_API_KEY`,
`LLM_API_KEY`, `LLM_BASE_URL`, `LLM_MODEL`, `MC_DEFAULT_SERVER`,
`NEWS_CHANNEL_ID`, `OCR_SPACE_KEY`, `OWNER_NUMBERS`, `STICKER_PACK_NAME`,
`STICKER_PACK_PUBLISHER`, `TENOR_API_KEY`, `YOU_API_KEY`.

Opcionales no configurados: `PAIR_PHONE`, `BOT_ROOT`, `BOT_HEAVY_CONCURRENCY`,
`CHANNEL_CHART_ALL_POSTS`, `SA_*`, `SS_*`, `YTDLP_BIN`, `EDGE_TTS_BIN`,
`OBSCURA_MCP_*`, `PARALLEL_*`, `WEATHER_MCP_URL`.

Archivos en los datos de los bots: presentes `assets/config.json`,
`assets/fonts/HackNerdFont-Regular.ttf`, `session.db`,
`baileys_store_cache.json`, `help_cache.json`, `assets/reminders.json`.
Presente `firasanscondensed-book.otf` en ambos (copiado el 2026-12-04).
`assets/banlist.json` y `assets/gatos_data.json` se crean solos al guardar;
`gatos_data.json` ya existe en `wsboms`.

### Reinicio remoto (`!restart` / `.restart`)

El comando de reinicio termina el proceso con código 1. En systemd el servicio
se levanta solo; en OpenRC hay que usar un wrapper con respawn:

```sh
#!/bin/sh
cd /mnt/hdd/bots/<bot> || exit 1
pid=""
trap 'kill $pid 2>/dev/null; exit 0' TERM INT
while :; do
  /home/buling/bin/whatsbot-<bot> &
  pid=$!
  wait $pid
  sleep 2
done
```

El init apunta `command=` a ese wrapper; el pidfile corresponde al wrapper.

## 9. Muestras de prueba

`test-stickers/` contiene WebP estáticos/animados con y sin alfa, GIF y audio
generados localmente para reproducir casos sin depender de WhatsApp.

## 10. Rupa

- `rupa.db` (+ `-wal`/`-shm`) y `assets/stickers_rupa/` (techo 100 MB).
- Voz: `OPENROUTER_API_KEY`, `RUPA_TTS_MODEL=qwen/qwen-audio-3.1-tts-flash`,
  `RUPA_TTS_VOICE=longanhuan_v3.1`, proveedor `alibaba`.
- Desactivada por defecto en grupos y DMs; `.rupa on` (admins/dueño).

## 11. Transcripción

- `.tr` y Rupa usan OpenRouter `/api/v1/audio/transcriptions` con `openai/whisper-large-v3-turbo` y `OPENROUTER_API_KEY` (fallback `GROQ_API_KEY`).
