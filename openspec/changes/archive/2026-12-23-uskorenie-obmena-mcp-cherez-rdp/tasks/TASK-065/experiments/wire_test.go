// Независимая сверка примеров на Go. Не использует код транспорта.
package vectors

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

func TestVectors(t *testing.T) {
	raw, err := os.ReadFile("../evidence/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var series map[string][]struct {
		Src, Type, Header string
		Payload           json.RawMessage
	}
	if err := json.Unmarshal(raw, &series); err != nil {
		t.Fatal(err)
	}
	codes := map[string]byte{
		"HELLO": 1, "WELCOME": 2, "RESUME": 3, "STATE": 4, "SYNCED": 5, "READY": 6,
		"REQUEST": 7, "RESULT": 8, "ACK": 9, "ERROR": 12, "CLOSE": 13, "CLOSED": 14, "BOUND": 16,
	}
	for name, count := range map[string]int{"normal": 14, "reconnect": 8, "incompatible": 2} {
		t.Run(name, func(t *testing.T) {
			if len(series[name]) != count {
				t.Fatalf("число сообщений %d", len(series[name]))
			}
			seq := map[string]uint32{"P": 0, "T": 0}
			for i, m := range series[name] {
				if _, ok := seq[m.Src]; !ok || codes[m.Type] == 0 {
					t.Fatalf("неизвестный отправитель или тип %d", i)
				}
				seq[m.Src]++
				h, err := hex.DecodeString(m.Header)
				u32 := binary.BigEndian.Uint32
				n := uint32(len(m.Payload))
				if err != nil || len(h) != 24 || string(h[:5]) != "MCPD\x01" ||
					h[5] != codes[m.Type] || h[6] != 0 || h[7] != 0 || u32(h[8:]) != seq[m.Src] ||
					u32(h[12:]) != n || u32(h[16:]) != 0 || u32(h[20:]) != n {
					t.Fatalf("заголовок %d %s", i, m.Type)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(m.Payload, &fields); err != nil {
					t.Fatal(err)
				}
				var data []byte
				var field string
				switch m.Type {
				case "REQUEST":
					var job map[string]any
					dec := json.NewDecoder(bytes.NewReader(fields["job"]))
					dec.UseNumber()
					if err := dec.Decode(&job); err != nil {
						t.Fatal(err)
					}
					data, err = json.Marshal(map[string]any{"params": job["params"], "tool": job["tool"]})
					if err != nil {
						t.Fatal(err)
					}
					field = "fp"
				case "RESULT":
					data, field = fields["body"], "digest"
				default:
					continue
				}
				if string(fields[field]) != fmt.Sprintf(`"%x"`, sha256.Sum256(data)) {
					t.Fatalf("отпечаток %d %s", i, field)
				}
			}
		})
	}
}
