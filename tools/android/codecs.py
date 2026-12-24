# Lists the emulator's video decoders that bacon serves (c2.goldfish.*, on
# the host's hardware through /dev/goldfish_address_space) in the SDK
# image's media_codecs.xml files: H.264 and HEVC. VP8 and VP9 go (the host
# has no such decoder), and so do the OMX ones (there is no OMX service).
# HEVC is added to media_codecs_google_video.xml's <Decoders>: the SDK
# lists it outside of any <Decoders> in media_codecs.xml, where it is not
# read. codecs.py VENDOR_ETC
import re, sys

etc = sys.argv[1]
drop = ["c2.goldfish.vp8.decoder", "c2.goldfish.vp9.decoder", "OMX.android.goldfish.h264.decoder",
        "OMX.android.goldfish.vp8.decoder", "OMX.android.goldfish.vp9.decoder"]
hevc = '''
        <MediaCodec name="c2.goldfish.hevc.decoder" type="video/hevc">
            <Limit name="size" min="96x96" max="4096x4096" />
            <Limit name="alignment" value="2x2" />
            <Limit name="block-size" value="16x16" />
            <Limit name="blocks-per-second" range="24-2073600" />
            <Limit name="bitrate" range="1-120000000" />
            <Limit name="frame-rate" range="1-480" />
            <Limit name="performance-point-3840x2160" value="30" />
            <Feature name="adaptive-playback" />
        </MediaCodec>'''
for name in ["media_codecs.xml", "media_codecs_google_video.xml"]:
    path = etc + "/" + name
    s = open(path).read()
    for n in drop:
        s = re.sub(r'\s*<MediaCodec name="%s"[^>]*?(/>|>.*?</MediaCodec>)' % re.escape(n), "", s, flags=re.S)
    if name == "media_codecs_google_video.xml" and "c2.goldfish.hevc.decoder" not in s:
        m = re.search(r'<MediaCodec name="c2\.goldfish\.h264\.decoder".*?</MediaCodec>', s, re.S)
        s = s[:m.end()] + hevc + s[m.end():]
    open(path, "w").write(s)
