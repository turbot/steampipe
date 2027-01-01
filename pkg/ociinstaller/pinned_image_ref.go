package ociinstaller

import (
	"fmt"

	"github.com/turbot/pipe-fittings/v2/ociinstaller"
	"github.com/turbot/steampipe/v2/pkg/constants"
)

// dbImageRef is the ref InstallDB downloads: the database image pinned by its manifest digest
func dbImageRef() *ociinstaller.ImageRef {
	return pinnedImageRef(constants.PostgresImageRef, constants.PostgresImageDigest)
}

// fdwImageRef is the ref InstallFdw downloads: the FDW image pinned by its manifest digest
func fdwImageRef() *ociinstaller.ImageRef {
	return pinnedImageRef(constants.FdwImageRef, constants.FdwImageDigest)
}

// pinnedImageRef returns the ref of the image tagged `ref` whose manifest digest is `digest`
// (ghcr.io/turbot/steampipe/fdw:2.3.0@sha256:<hex>). The downloader fetches it by the digest alone and
// refuses a manifest whose digest differs, so an image pushed later under the same tag is never installed.
func pinnedImageRef(ref, digest string) *ociinstaller.ImageRef {
	return ociinstaller.NewImageRef(ref + "@" + digest)
}

// checkPinnedVersion returns an error when the image downloaded by digest is not the version this
// release expects, as when a version in pkg/constants/db.go was bumped and its digest was not
func checkPinnedVersion(imageRef *ociinstaller.ImageRef, got, want string) error {
	if got != want {
		return fmt.Errorf("image %s is version '%s', expected '%s'", imageRef.RequestedRef, got, want)
	}
	return nil
}
