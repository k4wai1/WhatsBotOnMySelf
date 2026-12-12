# Muestras de stickers para pruebas offline

Archivos generados localmente con `ffmpeg`/Go (sin contenido de terceros).
Sirven para reproducir los casos reportados sin depender de WhatsApp.

| Archivo | Tipo | Caso que cubre |
|---|---|---|
| `static_opaque.webp` | WebP estático sin alfa | sticker cuadrado normal |
| `static_alpha_circle.webp` | WebP estático con alfa real | forma circular: debe conservarse en WebP/GIF |
| `static_alpha_border.webp` | WebP estático con alfa de borde | contenido rectangular: debe recortarse y salir como vídeo |
| `animated_alpha.webp` | WebP animado lossless con alfa | `.st` sobre WebP animado; decodificar con `webpmux`+`dwebp` |
| `animated_alpha_lossy.webp` | WebP animado lossy con alfa | variante comprimida |
| `gif_from_alpha.gif` | GIF animado con transparencia | entrada GIF con alfa; verificar fondo y tamaño |
| `gif_opaque.gif` | GIF animado sin alfa | entrada GIF opaca |
| `sample_with_audio.mp4` | MP4 con audio | sticker sonoro simulado ( vídeo + OGG ) |
| `audio.ogg` | OGG/Opus | audio suelto para armar un sticker con audio |
| `static_alpha_circle.png` | PNG con alfa | comparación y conversión |

## Reproducción rápida

```sh
# decodificar WebP animado sin ffmpeg
webpmux -get frame 1 animated_alpha.webp -o /tmp/f1.webp
dwebp -quiet /tmp/f1.webp -o /tmp/f1.png

# convertir a GIF con alfa
ffmpeg -framerate 10 -i anim_%03d.png \
  -filter_complex '[0:v]split[a][b];[a]palettegen=reserve_transparent=1[p];[b][p]paletteuse' \
  -loop 0 out.gif
```

Los tests que consumen estas muestras viven en `internal/addons/stickers_test.go`
y `internal/addons/ft_test.go`.
