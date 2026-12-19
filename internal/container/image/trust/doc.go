// Package trust decides whether an image's signatures satisfy the image
// signature policy.
//
// The policy is a file of rules. Each rule lists image patterns with the
// signers trusted for the images that match them. The package loads the file
// and verifies the signatures a registry stores for an image against it.
package trust
