// Isolated decoder for one buffered, native Go2 keyframe.
#include <wels/codec_api.h>
#include <iostream>
#include <memory>
#include <vector>
#include <string>

int main(int argc, char** argv) {
    const bool color = argc == 2 && std::string(argv[1]) == "--i420";
    if (argc != 1 && !color) return 1;
    std::vector<unsigned char> input((2 << 20) + 1);
    std::cin.read(reinterpret_cast<char*>(input.data()), input.size());
    const auto size = std::cin.gcount();
    if (size == 0 || !std::cin.eof()) return 1;

    ISVCDecoder* raw = nullptr;
    if (WelsCreateDecoder(&raw) != 0) return 1;
    std::unique_ptr<ISVCDecoder, decltype(&WelsDestroyDecoder)> decoder(raw, WelsDestroyDecoder);
    SDecodingParam params{};
    params.sVideoProperty.eVideoBsType = VIDEO_BITSTREAM_AVC;
    params.eEcActiveIdc = ERROR_CON_DISABLE;
    if (decoder->Initialize(&params) != 0) return 1;

    unsigned char* planes[3]{};
    SBufferInfo picture{};
    auto status = decoder->DecodeFrameNoDelay(input.data(), static_cast<int>(size), planes, &picture);
    // The Go2 stream can buffer the decoded IDR for presentation. This
    // input is one complete access unit, so drain it before reading luma.
    if (status == dsErrorFree && picture.iBufferStatus == 0) {
        int endOfStream = 1;
        if (decoder->SetOption(DECODER_OPTION_END_OF_STREAM, &endOfStream) != cmResultSuccess) return 1;
        status = decoder->FlushFrame(planes, &picture);
    }
    const auto& format = picture.UsrData.sSystemBuffer;
    if (status != dsErrorFree || picture.iBufferStatus != 1 || !planes[0] ||
        format.iWidth != 1280 || format.iHeight != 720 || format.iStride[0] < 1280) return 1;
    for (int row = 0; row < format.iHeight; ++row) {
        std::cout.write(reinterpret_cast<const char*>(planes[0] + row * format.iStride[0]), format.iWidth);
    }
    if (color) {
        if (!planes[1] || !planes[2] || format.iStride[1] < 640) return 1;
        for (int plane = 1; plane < 3; ++plane) {
            for (int row = 0; row < 360; ++row) {
                std::cout.write(reinterpret_cast<const char*>(planes[plane] + row * format.iStride[1]), 640);
            }
        }
    }
    return std::cout ? 0 : 1;
}
