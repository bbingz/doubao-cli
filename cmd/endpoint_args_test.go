package cmd

import (
	"reflect"
	"testing"
)

func TestMergeRepeatedEndpointFlags(t *testing.T) {
	got := mergeRepeatedEndpointFlags([]string{"doubao-cli", "-e", "https://panel.example.com", "--endpoint", "http://1.2.3.4", "-t", "tok", "--endpoint=https://5.6.7.8"})
	want := []string{"doubao-cli", "-t", "tok", "--endpoint=https://panel.example.com,http://1.2.3.4,https://5.6.7.8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeRepeatedEndpointFlags() = %#v, want %#v", got, want)
	}
}

func TestMergeRepeatedEndpointFlagsDoesNotSwallowNextFlag(t *testing.T) {
	got := mergeRepeatedEndpointFlags([]string{"doubao-cli", "-e", "-t", "tok"})
	want := []string{"doubao-cli", "-e", "-t", "tok"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeRepeatedEndpointFlags() = %#v, want %#v", got, want)
	}
}
