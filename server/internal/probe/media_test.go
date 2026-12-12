package probe

import "testing"

func TestParseMedia(t *testing.T) {
	m, err := parseMedia([]byte(`{"format":{"bit_rate":"5000000"},
	"streams":[
	 {"codec_type":"video","codec_name":"hevc","profile":"Main 10","level":150,"width":3840,"height":2160,"pix_fmt":"yuv420p10le","color_transfer":"smpte2084","avg_frame_rate":"24000/1001",
	  "side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":8}]},
	 {"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}},
	 {"codec_type":"audio","codec_name":"ac3","channels":6,"channel_layout":"5.1(side)","sample_rate":"48000","tags":{"language":"eng"},"disposition":{"default":1}},
	 {"codec_type":"audio","codec_name":"aac","channels":2},
	 {"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle"},
	 {"codec_type":"subtitle","codec_name":"subrip","disposition":{"forced":1}}],
	"chapters":[{"start_time":"0.0","end_time":"60.5","tags":{"title":"Intro"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Streams) != 5 || m.BitRate != 5_000_000 || len(m.Chapters) != 1 || m.Chapters[0].End != 60.5 {
		t.Fatalf("%+v", m)
	}
	v, a2, pgs, srt := m.Streams[0], m.Streams[2], m.Streams[3], m.Streams[4]
	if v.BitDepth != 10 || v.DVProfile != 8 || v.FPS < 23.9 || v.FPS > 24 {
		t.Errorf("video = %+v", v)
	}
	if a2.Index != 1 || pgs.Index != 0 || pgs.Text || srt.Index != 1 || !srt.Text || !srt.Forced {
		t.Errorf("audio 2 = %+v, pgs = %+v, srt = %+v", a2, pgs, srt)
	}
}
