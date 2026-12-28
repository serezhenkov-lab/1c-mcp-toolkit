package rdpshot

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"math/rand"
	"testing"
	"toolkit-proxy/internal/rdplink"
)

func TestStream(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 360, 320))
	rand.New(rand.NewSource(7)).Read(img.Pix)
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil || buf.Len() < rdplink.MaxFrame {
		t.Fatal("fixture")
	}
	for _, damage := range []string{"", "total", "id", "order", "sha", "payload", "drop", "paused", "png", "deadline"} {
		t.Run("transfer_"+damage, func(t *testing.T) {
			var stream Stream
			defer stream.Close()
			captures, calls := 0, 0
			live := true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			guard := func() bool { return live }
			data, err := Receive(ctx, Request{ID: "test", Mode: "desktop"}, rdplink.MinFrame, guard, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
				var q Request
				if rdplink.Decode(raw, &q) != nil {
					t.Fatal("request")
				}
				calls++
				b, e := stream.Part(q, rdplink.MinFrame, guard, func() ([]byte, string) {
					captures++
					if damage == "png" {
						return make([]byte, 10000), ""
					}
					return bytes.Clone(buf.Bytes()), ""
				})
				if e != nil || len(b)+256 > rdplink.MinFrame {
					t.Fatal("part")
				}
				if calls != 2 {
					return b, nil
				}
				var part Part
				if rdplink.Decode(b, &part) != nil {
					t.Fatal("decode")
				}
				switch damage {
				case "total":
					part.Total = MaxBytes + 1
				case "id":
					part.ID = "wrong"
				case "order":
					part.Offset++
				case "sha":
					part.Sum = digest(nil)
				case "payload":
					part.Data[0] ^= 1
				case "drop":
					return nil, rdplink.ErrLost
				case "paused":
					live = false
				case "deadline":
					cancel()
				}
				return json.Marshal(part)
			})
			if captures != 1 || calls < 2 {
				t.Fatal("capture count")
			}
			if damage == "" {
				if err != nil || !bytes.Equal(data, buf.Bytes()) || stream.data != nil {
					t.Fatal("transfer", err)
				}
			} else if err == nil || data != nil {
				t.Fatal("partial image")
			}
		})
	}
	if Size(16384, 16384) || Size(0, 1) || !Size(1920, 1080) {
		t.Fatal("limits")
	}
}
