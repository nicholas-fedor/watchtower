// Package watch follows the containers the Docker daemon starts.
//
// It tells its subscribers about each start as a hint. A subscriber reads the
// daemon's state again each time the stream opens, because events sent while
// the stream was closed are lost.
package watch
