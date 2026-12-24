package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

const putBlobChunk = 1 << 20

// Publisher supplies an authenticated registry connection and caller-owned
// signing and access policy. PublishManifest submits the signed manifest.
// Grant must verify recipient registrations before wrapping the fresh content
// key. It must not retain the key, which is cleared on return.
type Publisher struct {
	Registry        cloudpb.ArtifactRegistryServiceClient
	PublishManifest func(context.Context, *cloudpb.PublishArtifactRequest) (*cloudpb.PublishArtifactResponse, error)
	Grant           func(context.Context, string, []byte, []*cloudpb.RecipientKey) error
}

type imageBlob struct {
	digest string
	open   func() (io.ReadCloser, error)
}

// imageBlobs lists the config and layer blobs of img, each digest once (one
// content key gives equal plaintexts equal ciphertexts, which the registry
// refuses twice in one artifact).
func imageBlobs(img v1.Image) ([]imageBlob, error) {
	configName, err := img.ConfigName()
	if err != nil {
		return nil, err
	}
	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return nil, err
	}
	blobs := []imageBlob{{configName.String(), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rawConfig)), nil }}}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for _, l := range layers {
		d, err := l.Digest()
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(blobs, func(b imageBlob) bool { return b.digest == d.String() }) {
			blobs = append(blobs, imageBlob{d.String(), l.Compressed})
		}
	}
	return blobs, nil
}

// Publish encrypts an OCI image locally, uploads only requested ciphertext,
// and grants access only after Cloud acknowledges the uploads. The caller
// controls the parent scratch directory. Temporary files are removed on return.
func (p Publisher) Publish(ctx context.Context, org, releaseID string, img v1.Image, parent string) (*cloudpb.ArtifactManifest, error) {
	if p.Registry == nil || p.PublishManifest == nil || p.Grant == nil || org == "" || releaseID == "" || img == nil {
		return nil, fmt.Errorf("missing release, image, registry or signing policy")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(parent, "wendy-artifact-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	rawManifest, err := img.RawManifest()
	if err != nil {
		return nil, err
	}
	blobs, err := imageBlobs(img)
	if err != nil {
		return nil, err
	}
	contentKey := registrycrypto.NewKey()
	defer clear(contentKey)
	sum := sha256.Sum256(rawManifest)
	manifest := &cloudpb.ArtifactManifest{
		ManifestDigest: "sha256:" + hex.EncodeToString(sum[:]), OciManifest: rawManifest, Kind: cloudpb.ReleaseType_CONTAINER,
		ContentKeyId: registrycrypto.KeyID(contentKey), Aead: cloudpb.AeadSuite_AEAD_SUITE_AES_256_GCM_CHUNKED,
		// Always 64 KiB: the manifest digest does not cover chunk_size, so the
		// agent refuses chunks below 4 KiB (T14) and nothing here varies it.
		ChunkSize: registrycrypto.DefaultChunkSize,
	}
	files := map[string]string{} // ciphertext digest -> encrypted file
	for i, b := range blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := filepath.Join(work, fmt.Sprintf("blob-%d", i))
		enc, err := encryptBlobFile(path, b, contentKey)
		if err != nil {
			return nil, fmt.Errorf("encrypting %s: %w", b.digest, err)
		}
		files[enc.CiphertextDigest] = path
		manifest.Blobs = append(manifest.Blobs, &cloudpb.EncryptedBlob{
			PlaintextDigest: enc.PlaintextDigest, CiphertextDigest: enc.CiphertextDigest,
			PlaintextSize: enc.PlaintextSize, CiphertextSize: enc.CiphertextSize,
		})
	}

	resp, err := p.PublishManifest(ctx, &cloudpb.PublishArtifactRequest{OrganizationId: org, AppReleaseId: releaseID, Manifest: manifest})
	if err != nil {
		return nil, fmt.Errorf("publishing the artifact: %w", err)
	}
	if resp == nil {
		return nil, fmt.Errorf("Cloud returned no artifact receipt")
	}
	for _, digest := range resp.GetMissingCiphertextDigests() {
		i := slices.IndexFunc(manifest.Blobs, func(b *cloudpb.EncryptedBlob) bool { return b.CiphertextDigest == digest })
		if i < 0 {
			return nil, fmt.Errorf("Cloud asked for blob %s, which is not in this artifact", digest)
		}
		if err := UploadBlob(ctx, p.Registry, resp.GetUploadId(), manifest.Blobs[i], files[digest]); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.Grant(ctx, releaseID, contentKey, resp.GetAutoGrantKeys()); err != nil {
		return nil, err
	}
	return manifest, nil
}

// encryptBlobFile writes b's ciphertext to path.
func encryptBlobFile(path string, b imageBlob, contentKey []byte) (registrycrypto.Blob, error) {
	src, err := b.open()
	if err != nil {
		return registrycrypto.Blob{}, err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return registrycrypto.Blob{}, err
	}
	enc, err := registrycrypto.EncryptBlob(dst, src, contentKey, b.digest, registrycrypto.DefaultChunkSize)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	return enc, err
}

// UploadBlob streams one encrypted blob under the upload.
func UploadBlob(ctx context.Context, registry cloudpb.ArtifactRegistryServiceClient, uploadID string, blob *cloudpb.EncryptedBlob, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := registry.PutBlob(ctx)
	if err != nil {
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	err = stream.Send(&cloudpb.PutBlobRequest{Part: &cloudpb.PutBlobRequest_Header{Header: &cloudpb.PutBlobHeader{
		UploadId: uploadID, CiphertextDigest: blob.CiphertextDigest, CiphertextSize: blob.CiphertextSize,
	}}})
	buf := make([]byte, putBlobChunk)
	for err == nil {
		var n int
		n, err = f.Read(buf)
		if n > 0 {
			if sendErr := stream.Send(&cloudpb.PutBlobRequest{Part: &cloudpb.PutBlobRequest_Data{Data: buf[:n]}}); sendErr != nil {
				err = sendErr
			}
		}
	}
	if err != io.EOF {
		// A failed Send is explained by the stream's status.
		if _, recvErr := stream.CloseAndRecv(); recvErr != nil {
			err = recvErr
		}
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	if resp.GetCiphertextDigest() != blob.CiphertextDigest {
		return fmt.Errorf("Cloud stored %q for blob %s", resp.GetCiphertextDigest(), blob.CiphertextDigest)
	}
	return nil
}
