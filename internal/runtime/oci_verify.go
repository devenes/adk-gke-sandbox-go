package runtime

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// OCIManifestVerificationReport summarizes the verified multi-platform OCI index and per-platform binaries.
type OCIManifestVerificationReport struct {
	ArchivePath string                      `json:"archive_path"`
	IndexDigest string                      `json:"index_digest"`
	MediaType   string                      `json:"media_type"`
	Platforms   []OCIPlatformArtifactReport `json:"platforms"`
}

// OCIPlatformArtifactReport records the verified manifest, config, ELF binary machine, and optional GOCACHE seed stamp for a platform.
type OCIPlatformArtifactReport struct {
	Platform         string `json:"platform"`
	ManifestDigest   string `json:"manifest_digest"`
	ConfigDigest     string `json:"config_digest"`
	ConfigOS         string `json:"config_os"`
	ConfigArch       string `json:"config_arch"`
	ConfigUser       string `json:"config_user"`
	BinaryPath       string `json:"binary_path"`
	ELFMachine       string `json:"elf_machine"`
	GoCacheSeedStamp string `json:"gocache_seed_stamp,omitempty"`
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *ociPlatformSpec  `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociPlatformSpec struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

type ociIndex struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Manifests     []ociDescriptor `json:"manifests"`
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
}

type ociImageConfig struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		User string `json:"User"`
	} `json:"config"`
}

const maxMetadataBlobBytes = 4 * 1024 * 1024 // 4 MiB ceiling for JSON index/manifest/config blobs

// VerifyMultiArchOCIArchive inspects an OCI Image Layout tar archive produced by `docker buildx build --output type=oci`,
// confirming that the image index includes all required platforms (e.g., linux/amd64 and linux/arm64), that each platform's
// image config matches the target OS/arch, that the compiled Go ELF binary inside the image layers has the matching CPU
// architecture (EM_X86_64 vs EM_AARCH64), and (when requireGoCacheSeed is true) that /usr/local/share/gocache-seed/.seed-platform
// matches the target platform.
func VerifyMultiArchOCIArchive(archivePath, binaryPath string, requiredPlatforms []string, requireGoCacheSeed bool) (*OCIManifestVerificationReport, error) {
	metaBlobs, indexBytes, err := readOCIMetadataBlobs(archivePath)
	if err != nil {
		return nil, err
	}

	var topIndex ociIndex
	if err := json.Unmarshal(indexBytes, &topIndex); err != nil {
		return nil, fmt.Errorf("parse OCI index.json: %w", err)
	}
	if len(topIndex.Manifests) == 0 {
		return nil, errors.New("OCI index.json contains no manifests")
	}

	activeIndex := topIndex
	indexDigest := "index.json"
	first := topIndex.Manifests[0]
	if isIndexMediaType(first.MediaType) {
		indexDigest = first.Digest
		rawNested, ok := metaBlobs[digestBlobPath(first.Digest)]
		if !ok {
			return nil, fmt.Errorf("nested OCI index blob %s not found in archive", first.Digest)
		}
		if err := json.Unmarshal(rawNested, &activeIndex); err != nil {
			return nil, fmt.Errorf("parse nested OCI index %s: %w", first.Digest, err)
		}
	}

	platformDesc := make(map[string]ociDescriptor)
	for _, desc := range activeIndex.Manifests {
		if desc.Platform == nil {
			continue
		}
		if desc.Annotations != nil && desc.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		if desc.Platform.OS == "" || desc.Platform.OS == "unknown" || desc.Platform.Architecture == "" || desc.Platform.Architecture == "unknown" {
			continue
		}
		platKey := desc.Platform.OS + "/" + desc.Platform.Architecture
		platformDesc[platKey] = desc
	}

	cleanedBinPath := strings.TrimPrefix(path.Clean(binaryPath), "/")
	cleanedSeedPath := strings.TrimPrefix(path.Clean(PrewarmedGoCacheSeedDir+"/"+GoCacheSeedPlatformFile), "/")

	type platformPlan struct {
		reqPlat        string
		wantOS         string
		wantArch       string
		wantELFMachine elf.Machine
		desc           ociDescriptor
		manifest       ociManifest
		imgCfg         ociImageConfig
	}

	var plans []platformPlan
	neededLayerPaths := make(map[string]string) // blobPath -> mediaType

	for _, reqPlat := range requiredPlatforms {
		parts := strings.Split(reqPlat, "/")
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid required platform %q (want os/arch)", reqPlat)
		}
		wantOS, wantArch := parts[0], parts[1]
		wantELFMachine, err := expectedELFMachine(wantArch)
		if err != nil {
			return nil, err
		}

		desc, ok := platformDesc[reqPlat]
		if !ok {
			var found []string
			for k := range platformDesc {
				found = append(found, k)
			}
			return nil, fmt.Errorf("platform %q missing from OCI image index (found: %v)", reqPlat, found)
		}

		rawManifest, ok := metaBlobs[digestBlobPath(desc.Digest)]
		if !ok {
			return nil, fmt.Errorf("manifest blob %s for %s not found", desc.Digest, reqPlat)
		}
		var manifest ociManifest
		if err := json.Unmarshal(rawManifest, &manifest); err != nil {
			return nil, fmt.Errorf("parse manifest %s for %s: %w", desc.Digest, reqPlat, err)
		}

		rawCfg, ok := metaBlobs[digestBlobPath(manifest.Config.Digest)]
		if !ok {
			return nil, fmt.Errorf("config blob %s for %s not found", manifest.Config.Digest, reqPlat)
		}
		var imgCfg ociImageConfig
		if err := json.Unmarshal(rawCfg, &imgCfg); err != nil {
			return nil, fmt.Errorf("parse config %s for %s: %w", manifest.Config.Digest, reqPlat, err)
		}
		if imgCfg.OS != wantOS || imgCfg.Architecture != wantArch {
			return nil, fmt.Errorf("image config platform mismatch for %s: got %s/%s", reqPlat, imgCfg.OS, imgCfg.Architecture)
		}

		const maxAppLayerBytes = 25 * 1024 * 1024 // 25 MiB ceiling for application binary layers (skips large base OS/SDK layers)
		for _, layer := range manifest.Layers {
			if layer.Size <= 0 || layer.Size <= maxAppLayerBytes {
				neededLayerPaths[digestBlobPath(layer.Digest)] = layer.MediaType
			}
		}

		plans = append(plans, platformPlan{
			reqPlat:        reqPlat,
			wantOS:         wantOS,
			wantArch:       wantArch,
			wantELFMachine: wantELFMachine,
			desc:           desc,
			manifest:       manifest,
			imgCfg:         imgCfg,
		})
	}

	targetFiles := []string{cleanedBinPath}
	if requireGoCacheSeed {
		targetFiles = append(targetFiles, cleanedSeedPath)
	}
	extractedByLayer, err := scanOCILayersForFiles(archivePath, neededLayerPaths, targetFiles)
	if err != nil {
		return nil, err
	}

	report := &OCIManifestVerificationReport{
		ArchivePath: archivePath,
		IndexDigest: indexDigest,
		MediaType:   activeIndex.MediaType,
	}

	for _, plan := range plans {
		var binBytes []byte
		var seedBytes []byte
		for _, layer := range plan.manifest.Layers {
			layerKey := digestBlobPath(layer.Digest)
			files, ok := extractedByLayer[layerKey]
			if !ok {
				continue
			}
			if b, found := files[cleanedBinPath]; found {
				binBytes = b
			}
			if requireGoCacheSeed {
				if s, found := files[cleanedSeedPath]; found {
					seedBytes = s
				}
			}
		}

		if len(binBytes) == 0 {
			return nil, fmt.Errorf("binary %q not found in any layer of %s manifest (%s)", binaryPath, plan.reqPlat, plan.desc.Digest)
		}

		elfFile, err := elf.NewFile(bytes.NewReader(binBytes))
		if err != nil {
			return nil, fmt.Errorf("parse ELF binary %q in %s manifest: %w", binaryPath, plan.reqPlat, err)
		}
		gotMachine := elfFile.Machine
		_ = elfFile.Close()
		if gotMachine != plan.wantELFMachine {
			return nil, fmt.Errorf("ELF binary %q in %s manifest has machine %s, want %s", binaryPath, plan.reqPlat, gotMachine, plan.wantELFMachine)
		}

		var seedStamp string
		if requireGoCacheSeed {
			if len(seedBytes) == 0 {
				return nil, fmt.Errorf("gocache seed stamp %q not found in any layer of %s manifest", cleanedSeedPath, plan.reqPlat)
			}
			seedStamp = strings.TrimSpace(string(seedBytes))
			wantPrefix := plan.reqPlat + " go"
			if !strings.HasPrefix(seedStamp, wantPrefix) {
				return nil, fmt.Errorf("gocache seed stamp in %s manifest is %q, want prefix %q", plan.reqPlat, seedStamp, wantPrefix)
			}
		}

		report.Platforms = append(report.Platforms, OCIPlatformArtifactReport{
			Platform:         plan.reqPlat,
			ManifestDigest:   plan.desc.Digest,
			ConfigDigest:     plan.manifest.Config.Digest,
			ConfigOS:         plan.imgCfg.OS,
			ConfigArch:       plan.imgCfg.Architecture,
			ConfigUser:       plan.imgCfg.Config.User,
			BinaryPath:       binaryPath,
			ELFMachine:       gotMachine.String(),
			GoCacheSeedStamp: seedStamp,
		})
	}

	return report, nil
}

func isIndexMediaType(mt string) bool {
	return mt == "application/vnd.oci.image.index.v1+json" ||
		mt == "application/vnd.docker.distribution.manifest.list.v2+json"
}

func digestBlobPath(digest string) string {
	parts := strings.SplitN(digest, ":", 2)
	if len(parts) == 2 {
		return "blobs/" + parts[0] + "/" + parts[1]
	}
	return "blobs/sha256/" + digest
}

func expectedELFMachine(arch string) (elf.Machine, error) {
	switch arch {
	case "amd64":
		return elf.EM_X86_64, nil
	case "arm64":
		return elf.EM_AARCH64, nil
	default:
		return elf.EM_NONE, fmt.Errorf("unsupported architecture %q", arch)
	}
}

func readOCIMetadataBlobs(archivePath string) (map[string][]byte, []byte, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, fmt.Errorf("open OCI archive %q: %w", archivePath, err)
	}
	defer func() {
		_ = f.Close()
	}()

	tr := tar.NewReader(f)
	blobs := make(map[string][]byte)
	var indexBytes []byte

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read OCI tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		if name == "index.json" {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, nil, fmt.Errorf("read index.json: %w", err)
			}
			indexBytes = data
			continue
		}
		if strings.HasPrefix(name, "blobs/") && hdr.Size <= maxMetadataBlobBytes {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, nil, fmt.Errorf("read metadata blob %q: %w", name, err)
			}
			blobs[name] = data
		}
	}
	if len(indexBytes) == 0 {
		return nil, nil, fmt.Errorf("index.json not found in OCI archive %q", archivePath)
	}
	return blobs, indexBytes, nil
}

func scanOCILayersForFiles(archivePath string, neededLayers map[string]string, targetRelPaths []string) (map[string]map[string][]byte, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open OCI archive %q: %w", archivePath, err)
	}
	defer func() {
		_ = f.Close()
	}()

	wantSet := make(map[string]bool, len(targetRelPaths))
	for _, p := range targetRelPaths {
		wantSet[p] = true
	}

	result := make(map[string]map[string][]byte, len(neededLayers))
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read OCI tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		mediaType, needed := neededLayers[name]
		if !needed {
			continue
		}
		files, err := extractMatchingFilesFromLayerStream(tr, mediaType, wantSet)
		if err != nil {
			return nil, fmt.Errorf("scan layer %s: %w", name, err)
		}
		result[name] = files
	}
	return result, nil
}

func extractMatchingFilesFromLayerStream(layerStream io.Reader, mediaType string, wantSet map[string]bool) (map[string][]byte, error) {
	buf := bufio.NewReader(layerStream)
	magic, _ := buf.Peek(2)
	var r io.Reader = buf
	if strings.HasSuffix(mediaType, "+gzip") || (len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b) {
		gz, err := gzip.NewReader(buf)
		if err != nil {
			return nil, fmt.Errorf("gunzip layer: %w", err)
		}
		defer func() {
			_ = gz.Close()
		}()
		r = gz
	}

	found := make(map[string][]byte)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read layer tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		cleaned := strings.TrimPrefix(path.Clean(hdr.Name), "/")
		cleaned = strings.TrimPrefix(cleaned, "./")
		if wantSet[cleaned] {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("read %q from layer: %w", cleaned, err)
			}
			found[cleaned] = data
		}
	}
}
