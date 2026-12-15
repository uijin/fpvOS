// Display Annex-B HEVC from stdin as it arrives. There is no playback clock.
// Decode every reference picture, but only present the newest available one.
#include <libavcodec/avcodec.h>
#include <libavutil/time.h>
#include <SDL.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

int main(int argc, char **argv) {
    (void)argc;
    (void)argv;
    const AVCodec *codec = avcodec_find_decoder(AV_CODEC_ID_HEVC);
    AVCodecContext *decoder = avcodec_alloc_context3(codec);
    AVCodecParserContext *parser = av_parser_init(AV_CODEC_ID_HEVC);
    AVFrame *frame = av_frame_alloc(), *latest = av_frame_alloc();
    AVPacket *pkt = av_packet_alloc();
    if (!codec || !decoder || !parser || !frame || !latest || !pkt) return 1;
    decoder->thread_count = 1;
    decoder->flags |= AV_CODEC_FLAG_LOW_DELAY;
    if (avcodec_open2(decoder, codec, NULL) < 0) return 1;

    if (SDL_Init(SDL_INIT_VIDEO) < 0) {
        fprintf(stderr, "%s\n", SDL_GetError());
        return 1;
    }
    SDL_Window *window = SDL_CreateWindow("fpvOS | Live HEVC", SDL_WINDOWPOS_CENTERED,
        SDL_WINDOWPOS_CENTERED, 1280, 720, SDL_WINDOW_RESIZABLE | SDL_WINDOW_ALLOW_HIGHDPI);
    SDL_Renderer *renderer = window ? SDL_CreateRenderer(window, -1, SDL_RENDERER_ACCELERATED) : NULL;
    SDL_Texture *texture = NULL;
    int width = 0, height = 0, decoded = 0, shown = 0, result = 0;
    int64_t start = av_gettime_relative(), busy = 0, last = 0;
    if (!renderer) goto sdl_error;

    struct pollfd input = { .fd = STDIN_FILENO, .events = POLLIN };
    for (;;) {
        SDL_Event event;
        while (SDL_PollEvent(&event)) {
            if (event.type == SDL_QUIT || (event.type == SDL_KEYDOWN &&
                (event.key.keysym.sym == SDLK_q || event.key.keysym.sym == SDLK_ESCAPE))) goto done;
        }
        if (poll(&input, 1, 20) == 0) continue;
        uint8_t data[65536 + AV_INPUT_BUFFER_PADDING_SIZE];
        int n = (int)read(STDIN_FILENO, data, 65536);
        if (n <= 0) break;
        memset(data + n, 0, AV_INPUT_BUFFER_PADDING_SIZE);
        int64_t before = av_gettime_relative();
        for (int pos = 0; pos < n;) {
            int used = av_parser_parse2(parser, decoder, &pkt->data, &pkt->size,
                data + pos, n - pos, AV_NOPTS_VALUE, AV_NOPTS_VALUE, -1);
            if (used < 0 || (!used && !pkt->size)) { result = 1; goto done; }
            pos += used;
            if (!pkt->size || avcodec_send_packet(decoder, pkt) < 0) continue;
            while (avcodec_receive_frame(decoder, frame) == 0) {
                av_frame_unref(latest);
                av_frame_move_ref(latest, frame);
                decoded++;
            }
        }
        busy += av_gettime_relative() - before;
        if (!latest->data[0]) continue;
        // Drain bursts before rendering, but don't starve the window.
        if (av_gettime_relative() - last < 16000 && poll(&input, 1, 0) > 0) continue;
        if (latest->format != AV_PIX_FMT_YUV420P && latest->format != AV_PIX_FMT_YUVJ420P) {
            fprintf(stderr, "Expected 8-bit 4:2:0 HEVC\n");
            result = 1;
            break;
        }
        if (width != latest->width || height != latest->height) {
            width = latest->width;
            height = latest->height;
            SDL_SetYUVConversionMode(latest->color_range == AVCOL_RANGE_JPEG ?
                SDL_YUV_CONVERSION_JPEG : SDL_YUV_CONVERSION_AUTOMATIC);
            SDL_DestroyTexture(texture);
            texture = SDL_CreateTexture(renderer, SDL_PIXELFORMAT_IYUV,
                                        SDL_TEXTUREACCESS_STREAMING, width, height);
            if (!texture || SDL_RenderSetLogicalSize(renderer, width, height) < 0) goto sdl_error;
        }
        before = av_gettime_relative();
        if (SDL_UpdateYUVTexture(texture, NULL, latest->data[0], latest->linesize[0],
                latest->data[1], latest->linesize[1], latest->data[2], latest->linesize[2]) < 0 ||
            SDL_RenderClear(renderer) < 0 || SDL_RenderCopy(renderer, texture, NULL, NULL) < 0)
            goto sdl_error;
        SDL_RenderPresent(renderer);
        av_frame_unref(latest);
        shown++;
        last = av_gettime_relative();
        busy += last - before;
        if (last - start >= 5000000) {
            fprintf(stderr, "%dx%d: %.1f decoded/s, %.1f presented/s, %.2f ms CPU-side work/frame\n",
                width, height, decoded * 1e6 / (last - start), shown * 1e6 / (last - start),
                busy / (1000.0 * decoded));
            start = last;
            decoded = shown = 0;
            busy = 0;
        }
    }
    goto done;
sdl_error:
    fprintf(stderr, "%s\n", SDL_GetError());
    result = 1;
done:
    SDL_DestroyTexture(texture);
    SDL_DestroyRenderer(renderer);
    SDL_DestroyWindow(window);
    SDL_Quit();
    av_frame_free(&latest);
    av_frame_free(&frame);
    av_packet_free(&pkt);
    av_parser_close(parser);
    avcodec_free_context(&decoder);
    return result;
}
