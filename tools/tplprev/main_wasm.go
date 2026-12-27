//go:build wasm

package main

import (
	"errors"
	"fmt"
	"syscall/js"

	"github.com/nicholas-fedor/tplprev/internal/metadata"
	"github.com/nicholas-fedor/tplprev/internal/preview"
)

var (
	// errInvalidJSArg is returned when a WASM argument is not a string or collection.
	errInvalidJSArg = errors.New("invalid states or levels argument")

	// errMissingJSArgs is returned when the page passes fewer than three arguments.
	errMissingJSArgs = errors.New("requires template, states and levels arguments")
)

// main registers the renderer as WATCHTOWER.tplprev for the preview page.
func main() {
	fmt.Println("tplprev " + metadata.String())

	js.Global().Set("WATCHTOWER", js.ValueOf(map[string]any{
		"tplprev": js.FuncOf(jsTplPrev),
	}))

	// The page can call the renderer only while the program runs, so it never exits.
	<-make(chan bool)
}

// jsTplPrev renders a notification template for the preview page.
//
// A failure is a JavaScript Error, since a template can output any text and
// the page could not tell an error message apart from it.
//
// Parameters:
//   - args: The template, the container states, and the log levels.
//
// Returns:
//   - any: The rendered text, or an Error when the arguments are invalid or the
//     template fails.
func jsTplPrev(_ js.Value, args []js.Value) any {
	if len(args) < 3 {
		return jsError(errMissingJSArgs)
	}

	input := args[0].String()

	states, err := statesFromJS(args[1])
	if err != nil {
		return jsError(err)
	}

	levels, err := levelsFromJS(args[2])
	if err != nil {
		return jsError(err)
	}

	result, err := preview.Render(input, states, levels)
	if err != nil {
		return jsError(err)
	}

	return result
}

// jsError converts a Go error to a JavaScript Error.
//
// Parameters:
//   - err: The error to convert.
//
// Returns:
//   - js.Value: The Error object with the error's message.
func jsError(err error) js.Value {
	return js.Global().Get("Error").New(err.Error())
}

// statesFromJS converts a JavaScript value to container states.
//
// Parameters:
//   - arg: A string with one character per state, or an array of state names.
//
// Returns:
//   - []preview.State: The states in the order given.
//   - error: Non-nil if the value is neither a string nor an array.
func statesFromJS(arg js.Value) ([]preview.State, error) {
	isArray, isTypedArray := jsCollectionFlags(arg)
	switch classifyJSType(arg.Type().String(), isArray, isTypedArray) {
	case jsKindString:
		return preview.StatesFromString(arg.String()), nil
	case jsKindCollection:
		states := make([]preview.State, 0, arg.Length())
		for i := range arg.Length() {
			states = append(states, preview.State(arg.Index(i).String()))
		}

		return states, nil
	default:
		return nil, errInvalidJSArg
	}
}

// levelsFromJS converts a JavaScript value to log levels.
//
// Parameters:
//   - arg: A string with one character per level, or an array of level names.
//
// Returns:
//   - []preview.LogLevel: The levels in the order given.
//   - error: Non-nil if the value is neither a string nor an array.
func levelsFromJS(arg js.Value) ([]preview.LogLevel, error) {
	isArray, isTypedArray := jsCollectionFlags(arg)
	switch classifyJSType(arg.Type().String(), isArray, isTypedArray) {
	case jsKindString:
		return preview.LevelsFromString(arg.String()), nil
	case jsKindCollection:
		levels := make([]preview.LogLevel, 0, arg.Length())
		for i := range arg.Length() {
			levels = append(levels, preview.LogLevel(arg.Index(i).String()))
		}

		return levels, nil
	default:
		return nil, errInvalidJSArg
	}
}

// jsCollectionFlags reports which kind of JavaScript array a value is.
//
// Parameters:
//   - arg: The value to check.
//
// Returns:
//   - isArray: True for an Array.
//   - isTypedArray: True for a typed array, such as Uint8Array, or a DataView.
func jsCollectionFlags(arg js.Value) (isArray, isTypedArray bool) {
	if arg.Type() != js.TypeObject {
		return false, false
	}

	array := js.Global().Get("Array")
	if array.Truthy() {
		isArray = array.Call("isArray", arg).Bool()
	}

	arrayBuffer := js.Global().Get("ArrayBuffer")
	if arrayBuffer.Truthy() {
		isView := arrayBuffer.Get("isView")
		if isView.Truthy() {
			isTypedArray = arrayBuffer.Call("isView", arg).Bool()
		}
	}

	return isArray, isTypedArray
}
