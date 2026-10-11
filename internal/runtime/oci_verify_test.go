package runtime_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
)

func minimalELF64Header(machine elf.Machine) []byte {
	buf := make([]byte, 64)
	// ELF magic: 0x7f 'E' 'L' 'F'
	buf[0] = 0x7f
	buf[1] = 'E'
	buf[2] = 'L'
	buf[3] = 'F'
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(machine))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(buf[52:54], 64) // e_ehsize
	return buf
}

func makeLayerTar(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", name, err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close layer tar: %v", err)
	}
	return buf.Bytes()
}

type syntheticPlatformInput struct {
	os        string
	arch      string
	machine   elf.Machine
	seedStamp string
}

func buildSyntheticOCIArchive(t *testing.T, binaryPath string, platforms []syntheticPlatformInput) string {
	t.Helper()
	blobs := make(map[string][]byte)
	addBlob := func(data []byte) (string, int64) {
		sum := sha256.Sum256(data)
		dgst := "sha256:" + hex.EncodeToString(sum[:])
		blobs["blobs/sha256/"+hex.EncodeToString(sum[:])] = data
		return dgst, int64(len(data))
	}

	type desc struct {
		MediaType string            `json:"mediaType"`
		Digest    string            `json:"digest"`
		Size      int64             `json:"size"`
		Platform  map[string]string `json:"platform,omitempty"`
	}

	var manifestDescs []desc
	for _, p := range platforms {
		layerFiles := map[string][]byte{
			strings.TrimPrefix(binaryPath, "/"): minimalELF64Header(p.machine),
		}
		if p.seedStamp != "" {
			seedRel := strings.TrimPrefix(runtime.PrewarmedGoCacheSeedDir+"/"+runtime.GoCacheSeedPlatformFile, "/")
			layerFiles[seedRel] = []byte(p.seedStamp + "\n")
		}
		layerBytes := makeLayerTar(t, layerFiles)
		layerDigest, layerSize := addBlob(layerBytes)

		cfgJSON, _ := json.Marshal(map[string]any{
			"os":           p.os,
			"architecture": p.arch,
			"config": map[string]any{
				"User": "65532:65532",
			},
		})
		cfgDigest, cfgSize := addBlob(cfgJSON)

		manifestJSON, _ := json.Marshal(map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.oci.image.manifest.v1+json",
			"config": desc{
				MediaType: "application/vnd.oci.image.config.v1+json",
				Digest:    cfgDigest,
				Size:      cfgSize,
			},
			"layers": []desc{
				{
					MediaType: "application/vnd.oci.image.layer.v1.tar",
					Digest:    layerDigest,
					Size:      layerSize,
				},
			},
		})
		mDigest, mSize := addBlob(manifestJSON)
		manifestDescs = append(manifestDescs, desc{
			MediaType: "application/vnd.oci.image.manifest.v1+json",
			Digest:    mDigest,
			Size:      mSize,
			Platform: map[string]string{
				"os":           p.os,
				"architecture": p.arch,
			},
		})
	}

	nestedIndexJSON, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     manifestDescs,
	})
	nestedDigest, nestedSize := addBlob(nestedIndexJSON)

	topIndexJSON, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []desc{
			{
				MediaType: "application/vnd.oci.image.index.v1+json",
				Digest:    nestedDigest,
				Size:      nestedSize,
			},
		},
	})

	archivePath := filepath.Join(t.TempDir(), "image-oci.tar")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	tw := tar.NewWriter(f)
	writeEntry := func(name string, data []byte) {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
	}
	writeEntry("index.json", topIndexJSON)
	for name, data := range blobs {
		writeEntry(name, data)
	}
	_ = tw.Close()
	_ = f.Close()
	return archivePath
}

func TestVerifyMultiArchOCIArchive(t *testing.T) {
	t.Parallel()

	t.Run("valid multi-arch archive with matching ELF binaries and gocache seed stamps passes", func(t *testing.T) {
		archive := buildSyntheticOCIArchive(t, "/usr/local/bin/sandbox-runtime", []syntheticPlatformInput{
			{os: "linux", arch: "amd64", machine: elf.EM_X86_64, seedStamp: "linux/amd64 go1.27.2"},
			{os: "linux", arch: "arm64", machine: elf.EM_AARCH64, seedStamp: "linux/arm64 go1.27.2"},
		})

		rep, err := runtime.VerifyMultiArchOCIArchive(archive, "/usr/local/bin/sandbox-runtime", []string{"linux/amd64", "linux/arm64"}, true)
		if err != nil {
			t.Fatalf("VerifyMultiArchOCIArchive failed: %v", err)
		}
		if len(rep.Platforms) != 2 {
			t.Fatalf("len(Platforms) = %d, want 2", len(rep.Platforms))
		}
	})

	t.Run("single-arch archive missing linux/amd64 is rejected", func(t *testing.T) {
		archive := buildSyntheticOCIArchive(t, "/usr/local/bin/agent", []syntheticPlatformInput{
			{os: "linux", arch: "arm64", machine: elf.EM_AARCH64},
		})

		_, err := runtime.VerifyMultiArchOCIArchive(archive, "/usr/local/bin/agent", []string{"linux/amd64", "linux/arm64"}, false)
		if err == nil || !strings.Contains(err.Error(), `platform "linux/amd64" missing`) {
			t.Fatalf("expected missing linux/amd64 error, got: %v", err)
		}
	})

	t.Run("mismatched ELF binary architecture inside linux/amd64 manifest is rejected", func(t *testing.T) {
		archive := buildSyntheticOCIArchive(t, "/usr/local/bin/agent", []syntheticPlatformInput{
			// Bug simulation: arm64 binary placed inside linux/amd64 manifest!
			{os: "linux", arch: "amd64", machine: elf.EM_AARCH64},
			{os: "linux", arch: "arm64", machine: elf.EM_AARCH64},
		})

		_, err := runtime.VerifyMultiArchOCIArchive(archive, "/usr/local/bin/agent", []string{"linux/amd64", "linux/arm64"}, false)
		if err == nil || !strings.Contains(err.Error(), "ELF binary") {
			t.Fatalf("expected ELF machine mismatch error, got: %v", err)
		}
	})

	t.Run("mismatched gocache seed platform inside linux/amd64 manifest is rejected", func(t *testing.T) {
		archive := buildSyntheticOCIArchive(t, "/usr/local/bin/sandbox-runtime", []syntheticPlatformInput{
			{os: "linux", arch: "amd64", machine: elf.EM_X86_64, seedStamp: "linux/arm64 go1.27.2"},
			{os: "linux", arch: "arm64", machine: elf.EM_AARCH64, seedStamp: "linux/arm64 go1.27.2"},
		})

		_, err := runtime.VerifyMultiArchOCIArchive(archive, "/usr/local/bin/sandbox-runtime", []string{"linux/amd64", "linux/arm64"}, true)
		if err == nil || !strings.Contains(err.Error(), "gocache seed stamp") {
			t.Fatalf("expected gocache seed stamp mismatch error, got: %v", err)
		}
	})
}
