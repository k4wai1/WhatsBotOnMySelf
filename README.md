<div align="center">

<img src="assets/logo.png" alt="WhatsBotOnMySelf" width="180" />

# 🤖 WhatsBotOnMySelf

**Tu WhatsApp personal, con superpoderes.**
Self-bot de WhatsApp escrito en **Rust** (reescritura completa de la versión en Go).

![Rust](https://img.shields.io/badge/Rust-1.85%2B-orange?logo=rust)
![License](https://img.shields.io/badge/Licencia-GPL--3.0-o-later-blue)
![Tests](https://img.shields.io/badge/tests-942%20verdes-brightgreen)
![Build](https://img.shields.io/badge/build-est%C3%A1tico-~30MB-brightgreen)

*El mismo bot de siempre, con ~15× menos memoria: ~15 MB de RSS en vivo frente a ~224 MB del Go. 💙*

</div>

---

> ⚠️ **Aviso importante (léelo, por favor)**
> Esto es un **self-bot**: se conecta con **tu cuenta personal de WhatsApp**, no con la API de negocios.
> Puede **violar los Términos del Servicio de WhatsApp**. Úsalo bajo tu propio riesgo y en tu propia cuenta.

---

## 🚀 Inicio rápido en 60 segundos

TL;DR: **clonar → compilar → ejecutar → escanear el QR**.

```bash
git clone https://github.com/k4wai1/WhatsBotOnMySelf.git
cd WhatsBotOnMySelf
cp .env.example .env   # rellena OWNER_NUMBERS y tus claves
cargo build --release --bin whatsbot
./target/release/whatsbot
```

En la terminal aparecerá un QR. Escanéalo desde **WhatsApp → Dispositivos vinculados**.

¿No puedes escanear? Usa el código de vinculación (8 caracteres):

```bash
./target/release/whatsbot --pair 584120000000
# o define PAIR_PHONE=584120000000 en tu .env
```

> 💡 Sustituye el número por el de **tu cuenta**, con código de país y sin `+`.

Cuando todo salga bien verás:

```text
WhatsApp Web conectado
whatsbot escuchando WhatsApp Web. Ctrl-C para salir.
```

Requisitos: Rust 1.85+ y, para algunos comandos, `ffmpeg`/`ffprobe`, ImageMagick
(`convert`), `poppler-utils` (`pdftotext`), `tesseract-ocr`, `yt-dlp` y
`fastfetch`. Sin ellos, esos comandos responden error sin tumbar el bot.

> ℹ️ **Modo consola:** con `WA_WEB=0` el binario no conecta a WhatsApp y lee
> comandos desde stdin (útil para pruebas). Por defecto arranca en modo
> WhatsApp, igual que la versión Go.

---

## 🧠 ¿Qué es y qué hace?

**WhatsBotOnMySelf** es un asistente que vive en tu WhatsApp. Le escribes un comando y él hace el trabajo: convierte stickers, transcribe audios, resume conversaciones, busca videos, genera imágenes con IA y mucho más.

Es **silencioso**: en vez de llenar el chat de mensajes, reacciona con un emoji sobre tu mensaje para decirte «estoy trabajando ⏳» o «ya está ✅». El texto solo aparece cuando hay un resultado útil que leer.

### ✨ Características

- 🧩 **Modular**: cada función es un addon independiente en `crates/whatsbot-addons/`.
- 🤫 **Interfaz limpia**: reacciones en vez de spam.
- 🔁 **Reconexión automática**: el transporte `wa-rs` reconecta si cae la conexión.
- 📦 **Un solo binario**: ~30 MB estático (release con LTO + strip), sin runtimes.
- 💾 **Huella mínima**: ~15 MB de RSS en vivo; pensado para VPS de 93 MB de RAM.
- 🔐 **Sesión propia** en `session.db` (SQLite), separada por cada instancia.
- 🛠️ **Herramientas reales**: usa `ffmpeg`, `yt-dlp`, `edge-tts` y Chrome cuando hace falta.
- 📚 **Ayuda viva**: `!help` se regenera solo cuando cambian los addons.

---

## 🗂️ Comandos por categoría

Los comandos se escriben con un prefijo. Los prefijos por defecto son **`,` `!` `/`**. En esta doc verás ejemplos con `!`.

| Categoría | Qué incluye |
|---|---|
| 🎨 Stickers e imágenes | `.st`, `.sa`, `.ft`, `.fx`, `.cita`, `.wallpaper`, `.qr`, `.ss` |
| 🎵 Audio y voz | `.au`, `.tr`, `.resu`, `.voz`, `.cordial`, `.felix`, `.onreaccion` |
| 🧠 IA y traducción | `.chat`, `.img`, `.unread`, `.definir`, `.bal`, `.help` |
| ⬇️ Descargas | `.ytdl`, `.fetch`, `.paste`, `.acortar`, `.unzip`, `.dl` |
| 🛡️ Moderación y grupos | `.ban`, `.mute`, `.rm`, `.add`, `.pin`, `.top`, `.list` |
| 🧰 Utilidades | `.ping`, `.rem`, `.a`, `.dado`, `.qr`, `.prefix`, `.files` |
| 💰 Información | `.tasas`, `.graf`, `.cedula`, `.git`, `.sysinfo`, `.info` |
| 🎮 Diversión | `.gato`, `.blue`, `.cat`, `.furry`, `.sushi`, `.ttt`, `.love` |
| 🆕 Extras de esta reescritura | `.factn` (cobertura de fibra), `.cons` (consulta de deuda, solo dueños) |

> 🔎 ¿No sabes cómo se llama? Escribe `!help` para ver el menú o `!help st` para ver los detalles de un comando.

---

## 🌳 Estructura del proyecto

```text
WhatsBotOnMySelf/
├── Cargo.toml               ← workspace y perfil release (LTO fat, strip)
├── crates/
│   ├── whatsbot-core/       ← router, contexto, rutas y tipos base
│   ├── whatsbot-addons/     ← los ~114 comandos (un .rs por función)
│   ├── whatsbot-transport-wa/ ← transporte WhatsApp sobre wa-rs
│   └── whatsbot-bot/        ← binario `whatsbot` (consola o WhatsApp real)
├── vendor/                  ← wa-rs vendorizado (MIT)
├── assets/                  ← fuentes, audios, imágenes y config.json
├── files/                   ← archivos que el bot explora con .files
├── deploy/vps/              ← despliegue Alpine/OpenRC para VPS mínimos
├── .env                     ← tus API keys (¡no compartir!)
├── .env.example             ← plantilla de configuración
└── session.db               ← tu sesión de WhatsApp (¡no compartir!)
```

---

## 🔄 Actualizar

```bash
cd /ruta/a/WhatsBotOnMySelf
git pull
cargo build --release --bin whatsbot
# Detén primero la instancia en curso y luego sustituye el binario.
```

> ⚠️ **Nunca reemplaces el binario mientras el bot está corriendo.** Detén primero, siempre.

---

## 🛑 Detener

| Situación | Comando |
|---|---|
| Estás en la terminal | `Ctrl + C` |
| Desde el propio WhatsApp | `!restart` (reinicia el proceso) |

---

## 📖 Documentación

- [Índice de documentación](docs/README.md)
- [Notas de la reescritura en Rust](docs/RUST-PORT.md)
- Plantilla de configuración: [`.env.example`](.env.example)

---

## ✅ Verificación

```bash
cargo clippy --workspace --all-targets -- -D warnings
cargo test --workspace   # 942 tests
```

---

## 📄 Licencia y créditos

- **WhatsBotOnMySelf (Go y esta reescritura en Rust)**: [GPL-3.0](LICENSE), © k4wai1 y Dicov.
  Este programa es software libre: puedes redistribuirlo y modificarlo bajo los términos de la GNU General Public License v3 o posterior. Se distribuye **sin ninguna garantía**.
- **Reescritura en Rust**: Dicov — <https://github.com/SrDicov>.
- **Transporte WhatsApp**: `vendor/wa-rs*` (MIT, João Lucas de Oliveira Lopes) en lugar de whatsmeow.
- **Fuente**: Hack Nerd Font (SIL Open Font License 1.1, Source Foundry).

Gracias a whatsmeow (origen de la versión Go), wa-rs, FFmpeg, yt-dlp, Deno, edge-tts y a todas las librerías que hacen posible este proyecto. 💙

**Repo:** <https://github.com/k4wai1/WhatsBotOnMySelf>
