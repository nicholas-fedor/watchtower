//go:build wasm

package main

import (
	"syscall/js"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatesFromJSPlainObject(t *testing.T) {
	t.Parallel()

	obj := js.Global().Get("Object").New()

	got, err := statesFromJS(obj)
	require.ErrorIs(t, err, errInvalidJSArg)
	assert.Nil(t, got)
}

func TestLevelsFromJSPlainObject(t *testing.T) {
	t.Parallel()

	obj := js.Global().Get("Object").New()

	got, err := levelsFromJS(obj)
	require.ErrorIs(t, err, errInvalidJSArg)
	assert.Nil(t, got)
}

// TestJSTplPrev verifies that the preview page gets a template's output as a
// string, also when it reads like an error message, and every failure as a
// JavaScript Error.
func TestJSTplPrev(t *testing.T) {
	t.Parallel()

	noSamples := js.Global().Get("Array").New()

	tests := []struct {
		name    string
		args    []js.Value
		want    string
		wantErr string
	}{
		{
			name:    "output that reads like an error",
			args:    []js.Value{js.ValueOf("Error: <b>text</b>"), noSamples, noSamples},
			want:    "Error: <b>text</b>",
			wantErr: "",
		},
		{
			name:    "template that does not parse",
			args:    []js.Value{js.ValueOf("{{"), noSamples, noSamples},
			want:    "",
			wantErr: "failed to parse template",
		},
		{
			name:    "invalid states",
			args:    []js.Value{js.ValueOf("text"), js.Global().Get("Object").New(), noSamples},
			want:    "",
			wantErr: errInvalidJSArg.Error(),
		},
		{
			name:    "missing arguments",
			args:    []js.Value{js.ValueOf("text")},
			want:    "",
			wantErr: errMissingJSArgs.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := js.ValueOf(jsTplPrev(js.Undefined(), tt.args))

			if tt.wantErr != "" {
				require.True(t, got.InstanceOf(js.Global().Get("Error")))
				assert.Contains(t, got.Get("message").String(), tt.wantErr)

				return
			}

			require.Equal(t, js.TypeString, got.Type())
			assert.Equal(t, tt.want, got.String())
		})
	}
}
