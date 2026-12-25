// Package labels reads the Docker Compose labels Watchtower relies on.
//
// Compose labels supply the service identities used for dependency ordering.
// They also confirm that a container with a temporary name is a replacement that
// Compose hasn't finished. When Watchtower recreates a container, it maps the
// image label to the new image in the form Compose recorded.
package labels
