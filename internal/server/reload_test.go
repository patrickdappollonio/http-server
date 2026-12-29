package server

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"unsafe"
)

// A field of Server is in one of three places when the settings are read again.
// A field in none of them fails this test, and whoever adds it decides:
//
//   - A setting has a flagName tag, and is filled in from the command line, the
//     environment and the settings file, as at startup.
//   - What a server is given or works out for its own settings is in fresh: the
//     new server starts without it and gets its own, on the way it does at startup.
//   - What must outlast the change is in handedOn, and Successor passes it on. A
//     limit that all requests share belongs there: requests with the old settings
//     can still be in progress, and would not count towards a new limit.
func TestReloadHasAPlaceForEveryServerField(t *testing.T) {
	fresh := []string{
		"LogOutput", "ConfigFilePrefix", "LoadedSettings", "SkipForceDownloadFiles",
		"etagMaxSizeBytes", "markdownMaxBytes", "notFoundPage", "redirects", "loadedRules",
		"cacheBuster", "templates", "version",
		"forbiddenPrefixes", "forbiddenSuffixes", "forbiddenMatches",
	}
	handedOn := []string{"SettingsFile", "earlierFiles"}

	// The running server has something in every field.
	running := &Server{LogOutput: io.Discard}
	for _, file := range []struct {
		name string
		into **LoadedFile
	}{{"settings", &running.LoadedSettings}, {"rules", &running.loadedRules}} {
		location := filepath.Join(t.TempDir(), file.name)
		if err := os.WriteFile(location, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, loaded, err := ReadLoadedFile(location)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { loaded.file.Close() })
		*file.into = loaded
	}
	running.earlierFiles = []*LoadedFile{running.LoadedSettings}

	fields := reflect.VisibleFields(reflect.TypeFor[Server]())
	for _, field := range fields {
		// The reflect package only sets exported fields without this.
		value := reflect.ValueOf(running).Elem().FieldByIndex(field.Index)
		value = reflect.NewAt(value.Type(), unsafe.Pointer(value.UnsafeAddr())).Elem()
		if !value.IsZero() {
			continue
		}

		switch value.Kind() {
		case reflect.Bool:
			value.SetBool(true)
		case reflect.Int, reflect.Int64:
			value.SetInt(1)
		case reflect.String:
			value.SetString("in use")
		case reflect.Slice:
			value.Set(reflect.MakeSlice(value.Type(), 1, 1))
		case reflect.Pointer:
			value.Set(reflect.New(value.Type().Elem()))
		case reflect.Map:
			value.Set(reflect.MakeMap(value.Type()))
		case reflect.Chan:
			value.Set(reflect.MakeChan(value.Type(), 1))
		default:
			t.Errorf("this test has no value to give Server.%s, a %s", field.Name, value.Type())
		}
	}

	next := reflect.ValueOf(running.Successor()).Elem()

	for _, field := range fields {
		passed := !next.FieldByIndex(field.Index).IsZero()

		switch {
		case slices.Contains(handedOn, field.Name):
			if !passed {
				t.Errorf("Successor() leaves Server.%s empty, want it handed on", field.Name)
			}
		case field.Tag.Get("flagName") != "" || slices.Contains(fresh, field.Name):
			if passed {
				t.Errorf("Successor() hands Server.%s on, want the new server to get its own", field.Name)
			}
		default:
			t.Errorf("Server.%s has no place in a reload: see the comment on this test for where it goes", field.Name)
		}
	}
}
