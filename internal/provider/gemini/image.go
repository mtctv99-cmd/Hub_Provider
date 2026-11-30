package gemini

import (
	"context"

	"sever_provider/internal/provider"
)

// Image is no longer supported: Gemini web image generation is disabled because
// the upstream no longer returns a downloadable asset for server-side sessions.
func (a *Adapter) Image(ctx context.Context, req provider.ImageRequest, secret []byte) (provider.ImageResponse, error) {
	return provider.ImageResponse{}, provider.ErrCapabilityUnsupported
}

func (a *Adapter) Video(ctx context.Context, req provider.VideoRequest, secret []byte) (provider.VideoResponse, error) {
	return provider.VideoResponse{}, provider.ErrCapabilityUnsupported
}
