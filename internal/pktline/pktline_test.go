package pktline

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.Line("command=%s", "fetch")
	w.Delim()
	w.Data(bytes.Repeat([]byte("x"), MaxPayload+10))
	w.Flush()
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&buf)
	want := []struct {
		k Kind
		n int
	}{{Data, len("command=fetch\n")}, {Delim, 0}, {Data, MaxPayload}, {Data, 10}, {Flush, 0}}
	for i, wt := range want {
		k, p, err := r.Read()
		if err != nil || k != wt.k || len(p) != wt.n {
			t.Fatalf("packet %d: %v %d %v, want %v %d", i, k, len(p), err, wt.k, wt.n)
		}
	}
	if _, _, err := r.Read(); err != io.EOF {
		t.Fatalf("at end: %v, want EOF", err)
	}
}

func TestInvalid(t *testing.T) {
	for _, in := range []string{"000", "0003", "zzzz", "0010abc", "ffff"} {
		if _, _, err := NewReader(bytes.NewReader([]byte(in))).Read(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", in, err)
		}
	}
}

func TestSideband(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	data := bytes.Repeat([]byte("y"), MaxPayload*2)
	if _, err := NewSideband(w, BandData).Write(data); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&buf)
	var got []byte
	for {
		k, p, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil || k != Data || p[0] != byte(BandData) {
			t.Fatalf("%v %v", k, err)
		}
		got = append(got, p[1:]...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("sideband data mismatch")
	}
}

func FuzzReader(f *testing.F) {
	f.Add([]byte("0014command=ls-refs\n00010000"))
	f.Add([]byte("0009done\n0000"))
	f.Add([]byte("0002"))
	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReader(bytes.NewReader(in))
		for range 1000 {
			k, p, err := r.Read()
			if err != nil {
				return
			}
			if k != Data && len(p) != 0 {
				t.Fatalf("%v packet with payload", k)
			}
			if len(p) > MaxPayload {
				t.Fatalf("payload of %d bytes", len(p))
			}
		}
	})
}
