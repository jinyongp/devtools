package dockerspec

import (
	"context"
	"fmt"
)

// ImageInfo is what the engine reports for an image reference.
type ImageInfo struct {
	ID       string
	Platform string
}

// Images is the engine view the controller uses to pin a spec's image.
type Images interface {
	// Resolve returns the local image an explicit or Compose-built reference
	// names. Missing images are a condition for the caller to report.
	Resolve(ctx context.Context, ref string) (ImageInfo, error)
	// HasCommand reports whether the image filesystem provides name on PATH.
	HasCommand(ctx context.Context, imageID, name string) (bool, error)
}

// Pin fixes the exact image ID and platform the request will run, and
// rejects Watch services whose image cannot apply deletions: Compose Watch
// removes files with `rm -rf` inside the container.
func Pin(ctx context.Context, spec Spec, images Images) (Spec, []Rejection, error) {
	info, err := images.Resolve(ctx, spec.Image.Ref)
	if err != nil {
		return Spec{}, nil, err
	}
	if info.ID == "" {
		return Spec{}, nil, fmt.Errorf("image %s resolved without an ID", spec.Image.Ref)
	}
	spec.Image.ID, spec.Image.Platform = info.ID, info.Platform
	if len(spec.Sync) > 0 {
		ok, err := images.HasCommand(ctx, info.ID, "rm")
		if err != nil {
			return Spec{}, nil, err
		}
		if !ok {
			return Spec{}, []Rejection{{Service: spec.Service, Field: "develop.watch", Reason: fmt.Sprintf("needs rm in image %s to apply deleted files; add rm to the image or remove develop.watch", spec.Image.Ref)}}, nil
		}
	}
	return spec, nil, nil
}
