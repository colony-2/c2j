package preparedtest

import "context"

type Manifest struct {
	Path string
	Data []byte
}

type manifestsKey struct{}

func WithManifests(ctx context.Context, manifests map[string]Manifest) context.Context {
	return context.WithValue(ctx, manifestsKey{}, manifests)
}

func ManifestFor(ctx context.Context, selector string) (Manifest, bool) {
	manifests, _ := ctx.Value(manifestsKey{}).(map[string]Manifest)
	manifest, ok := manifests[selector]
	return manifest, ok
}
