// Package watch follows the changes the Docker daemon makes to its containers.
//
// It tells its subscribers about each change as a hint. A subscriber reads the
// daemon's state again each time the stream opens, because events sent while
// the stream was closed are lost.
package watch
