// Package signature finds the signatures a registry stores for an image.
//
// A signature is stored as an artifact that refers to the image's digest, in
// the form of a Sigstore bundle or a Notary Project signature. Cosign releases
// before version 3 stored theirs under a tag instead. The package reads all
// three forms and verifies none of them.
package signature
