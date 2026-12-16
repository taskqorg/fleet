package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
)

const rendererPendingStage = ".renderer-stage"

var errRendererReleaseDiffers = errors.New("staged renderer release differs")

// rendererStageRefusal marks a refusal decided by the downloaded archive whose
// digest matched the signed one, together with the approval. Another download
// of the same bytes gives the same answer, so it is not repeated.
type rendererStageRefusal struct{ error }

func (e rendererStageRefusal) Unwrap() error { return e.error }

func syncRendererDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func writeSyncedRendererFile(path string, data io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, data)
	return errors.Join(copyErr, f.Sync(), f.Close())
}

func (u *updater) writeRendererRecord(path string, receipt contract.RendererQualification) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	temp := path + ".pending"
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer os.Remove(temp)
	if err := writeSyncedRendererFile(temp, bytes.NewReader(data), 0o600); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return u.rendererSyncDir(filepath.Dir(path))
}

func (a rendererApproval) archiveName() string {
	return "fleet-" + a.ReleaseVersion + "-linux-amd64.tgz"
}

// The release key signs the archive digest, so keep the original compressed
// archive and its detached signature as the proof for every staged component.
func (u *updater) stageRenderer(root string, a *rendererApproval) ([32]byte, error) {
	var zero [32]byte
	pending := filepath.Join(root, rendererPendingStage)
	if info, err := os.Lstat(pending); err == nil {
		parent, err := os.Stat(root)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || fileUID(info) != fileUID(parent) {
			return zero, errors.New("untrusted abandoned renderer stage")
		}
		if err := os.RemoveAll(pending); err != nil {
			return zero, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}

	dir := filepath.Join(root, a.ReleaseSHA)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return u.installRendererStage(root, pending, dir, a)
	} else if err != nil {
		return zero, err
	}
	digest, err := u.verifyRendererStage(dir, a)
	if err != nil {
		return zero, err
	}
	// An earlier process may have stopped after rename but before the barrier.
	if err := u.rendererSyncDir(root); err != nil {
		return zero, err
	}
	return digest, nil
}

func (u *updater) installRendererStage(root, pending, dir string, a *rendererApproval) ([32]byte, error) {
	var zero [32]byte
	at := u.base + "/download/v" + a.ReleaseVersion + "/"
	sums, sig, err := u.releaseSignature(at)
	if err != nil {
		return zero, err
	}
	want, err := verifySignedArchiveDigest(u.key, sums, sig, a.archiveName())
	if err != nil {
		return zero, err
	}
	if want != a.ReleaseSHA {
		return zero, errors.New("signed renderer archive differs from approval")
	}
	if err := os.Mkdir(pending, 0o700); err != nil {
		return zero, err
	}
	defer os.RemoveAll(pending)
	for _, proof := range []struct {
		name string
		data []byte
	}{{"SHA256SUMS", sums}, {"SHA256SUMS.sig", sig}} {
		if err := writeSyncedRendererFile(filepath.Join(pending, proof.name), bytes.NewReader(proof.data), 0o400); err != nil {
			return zero, err
		}
	}
	archive := filepath.Join(pending, a.archiveName())
	got, err := u.download(at+a.archiveName(), archive)
	if err != nil {
		return zero, err
	}
	if want != got {
		return zero, errors.New("downloaded renderer archive differs from signed digest")
	}
	f, err := os.OpenFile(archive, os.O_RDWR, 0)
	if err != nil {
		return zero, err
	}
	if err := errors.Join(f.Chmod(0o400), f.Sync(), f.Close()); err != nil {
		return zero, err
	}
	// Read the verified archive through once without writing: what fails here
	// (compression, tar entries, missing components) is in the signed bytes.
	err = walkRendererMembers(archive, func(_ string, input io.Reader) error {
		_, err := io.Copy(io.Discard, input)
		return err
	})
	if err != nil {
		return zero, rendererStageRefusal{err}
	}
	err = walkRendererMembers(archive, func(name string, input io.Reader) error {
		return writeSyncedRendererFile(filepath.Join(pending, name), input, 0o400)
	})
	if err != nil {
		return zero, err
	}
	digest, err := u.verifyRendererStage(pending, a)
	if errors.Is(err, errRendererReleaseDiffers) {
		return zero, rendererStageRefusal{err}
	}
	if err != nil {
		return zero, err
	}
	if err := u.rendererSyncDir(pending); err != nil {
		return zero, err
	}
	if err := os.Rename(pending, dir); err != nil {
		return zero, err
	}
	if err := u.rendererSyncDir(root); err != nil {
		return zero, err
	}
	return digest, nil
}

func (u *updater) verifyRendererStage(dir string, a *rendererApproval) ([32]byte, error) {
	var broker [32]byte
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return broker, errors.New("untrusted renderer stage directory")
	}
	parent, err := os.Stat(filepath.Dir(dir))
	if err != nil || fileUID(info) != fileUID(parent) {
		return broker, errors.New("untrusted renderer stage owner")
	}
	expected := map[string]bool{"release.json": true, "SHA256SUMS": true, "SHA256SUMS.sig": true, a.archiveName(): true}
	for _, name := range rendererComponents {
		expected[name] = true
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != len(expected) {
		return broker, errors.New("renderer stage inventory differs")
	}
	for _, file := range files {
		meta, err := file.Info()
		if err != nil || !expected[file.Name()] || !meta.Mode().IsRegular() ||
			meta.Mode().Perm() != 0o400 || fileUID(meta) != fileUID(info) {
			return broker, errors.New("untrusted renderer stage entry")
		}
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return broker, err
	}
	sig, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS.sig"))
	if err != nil {
		return broker, err
	}
	want, err := verifySignedArchiveDigest(u.key, sums, sig, a.archiveName())
	if err != nil {
		return broker, err
	}
	archive := filepath.Join(dir, a.archiveName())
	sum, err := rendererFileDigest(archive)
	if err != nil || want != a.ReleaseSHA || hex.EncodeToString(sum[:]) != want {
		return broker, errors.New("retained renderer archive differs from signed approval")
	}
	var release rendererRelease
	if !readJSON(filepath.Join(dir, "release.json"), &release) {
		return broker, errRendererReleaseDiffers
	}
	// The signed archive names its own commit; an approval built by the updater has none yet.
	if !hexSize(release.Commit, 20) {
		return broker, errRendererReleaseDiffers
	}
	if a.ReleaseCommit == "" {
		a.ReleaseCommit = release.Commit
	}
	if release != (rendererRelease{Version: a.ReleaseVersion, Commit: a.ReleaseCommit, Target: "linux-amd64"}) {
		return broker, errRendererReleaseDiffers
	}
	err = walkRendererMembers(archive, func(name string, input io.Reader) error {
		hash := sha256.New()
		if _, err := io.Copy(hash, input); err != nil {
			return err
		}
		got, err := rendererFileDigest(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got[:], hash.Sum(nil)) {
			return fmt.Errorf("staged renderer component %s differs from signed archive", name)
		}
		if name == "vm-broker.py" {
			broker = got
		}
		return nil
	})
	return broker, err
}

func rendererFileDigest(path string) ([32]byte, error) {
	var result [32]byte
	f, err := os.Open(path)
	if err != nil {
		return result, err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	copy(result[:], h.Sum(nil))
	return result, err
}

func walkRendererMembers(archive string, visit func(string, io.Reader) error) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	want := map[string]string{"release.json": "release.json"}
	for _, name := range rendererComponents {
		want["deploy/design-verifier/"+name] = name
	}
	seen := make(map[string]bool, len(want))
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := want[strings.TrimPrefix(header.Name, "./")]
		if name == "" {
			continue
		}
		if seen[name] || header.Typeflag != tar.TypeReg {
			return fmt.Errorf("invalid signed renderer component %s", name)
		}
		if err := visit(name, reader); err != nil {
			return err
		}
		seen[name] = true
	}
	if len(seen) != len(want) {
		return errors.New("signed release is missing renderer components")
	}
	return nil
}
