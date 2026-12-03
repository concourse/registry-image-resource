package commands

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/fatih/color"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/zstd"
	"github.com/sirupsen/logrus"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

func unpackImage(dest string, img v1.Image, debug bool, out io.Writer) error {
	layers, err := img.Layers()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dest, 0755); err != nil {
		return err
	}

	opts := []archive.ApplyOpt{archive.WithFilter(func(hdr *tar.Header) (bool, error) {
		return hdr.Typeflag != tar.TypeBlock && hdr.Typeflag != tar.TypeChar, nil
	})}
	if os.Getuid() != 0 || runtime.GOOS == "windows" {
		opts = append(opts, archive.WithNoSameOwner())
	}

	if debug {
		out = io.Discard
	}

	progress := mpb.New(mpb.WithOutput(out), mpb.WithAutoRefresh(), mpb.ForceTTY())
	defer progress.Shutdown()

	bars := make([]*mpb.Bar, len(layers))

	for i, layer := range layers {
		size, err := layer.Size()
		if err != nil {
			return err
		}

		digest, err := layer.Digest()
		if err != nil {
			return err
		}

		bars[i] = progress.AddBar(
			size,
			mpb.PrependDecorators(decor.Name(color.HiBlackString(digest.Hex[0:12]))),
			mpb.AppendDecorators(decor.CountersKibiByte("%.1f/%.1f")),
		)
	}

	for i, layer := range layers {
		logrus.Debugf("extracting layer %d of %d", i+1, len(layers))

		err := extractLayer(dest, layer, bars[i], opts...)
		if err != nil {
			return err
		}
	}

	return nil
}

func extractLayer(dest string, layer v1.Layer, bar *mpb.Bar, opts ...archive.ApplyOpt) (err error) {
	defer bar.SetTotal(-1, true)

	compressed, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := compressed.Close(); err == nil {
			err = closeErr
		}
	}()

	reader, closeDecoder, err := compressionReader(compressed, bar)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := closeDecoder(); err == nil {
			err = closeErr
		}
	}()

	_, err = archive.Apply(context.Background(), dest, reader, opts...)
	return err
}

type compressReaderClose func() error

// Layer compression magic numbers.
// https://en.wikipedia.org/wiki/List_of_file_signatures
var (
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
	gzipMagic = []byte{0x1f, 0x8b}
)

// compressionReader returns a reader over the uncompressed layer tar stream.
//
// It detects the compression from the layer's own leading bytes rather than
// trusting the declared media type. Builders and registries don't always label
// zstd layers with the OCI media type (types.OCILayerZStd); BuildKit pushing
// with Docker schema2 emits application/vnd.docker.image.rootfs.diff.tar.zstd,
// which a media-type switch mis-routes to gzip and fails with
// "gzip: invalid header". Sniffing the magic bytes handles gzip, zstd, and
// uncompressed tar regardless of how the layer is labeled.
func compressionReader(layer io.ReadCloser, bar *mpb.Bar) (io.Reader, compressReaderClose, error) {
	var cr io.Reader
	var crc func() error

	pr, err := bar.ProxyReader(layer)
	if err != nil {
		return nil, nil, fmt.Errorf("creating progress bar's proxy reader: %w:", err)
	}

	br := bufio.NewReader(pr)
	leadingBytes, err := br.Peek(4)
	if err != nil && err != io.EOF {
		return nil, nil, err
	}

	switch {
	case bytes.HasPrefix(leadingBytes, zstdMagic):
		reader, err := zstd.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		cr = reader
		crc = func() error { reader.Close(); return nil }

	case bytes.HasPrefix(leadingBytes, gzipMagic):
		reader, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		cr = reader
		crc = func() error { return reader.Close() }

	default:
		// Uncompressed tar (or unknown) — read the stream as-is.
		cr = br
		crc = func() error { return nil }
	}

	return cr, crc, nil
}
