package content

import (
	"context"

	"github.com/open-rails/contentkit/media"
)

// Avatars resolves public profile avatars for authors rendered inside content responses.
type Avatars interface {
	Avatars(ctx context.Context, ids ...string) ([]media.PublicImage, error)
}
