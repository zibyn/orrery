package dockerfile

import (
	"reflect"
	"testing"
)

func TestSecretIDs(t *testing.T) {
	text := "FROM alpine:3.22\n" +
		"RUN --mount=type=secret,id=token cat /run/secrets/token\n"
	want := []string{"token"}
	if got := SecretIDs(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("SecretIDs = %#v, want %#v", got, want)
	}
}

func TestSecretIDsOptionsAndLines(t *testing.T) {
	text := "FROM alpine:3.22\n" +
		"# RUN --mount=type=secret,id=commented\n" +
		"RUN --mount=type=secret,id=first,target=/root/.npmrc,required=true,env=NPM_TOKEN \\\n" +
		"    --mount=type=bind,id=bound,target=/ctx \\\n" +
		"    --mount=type=secret,id=second --mount=type=secret,id=first npm ci\n" +
		"run --mount=type=secret,id=third echo --mount=type=secret,id=notaflag\n" +
		"RUN --mount=type=bind,id=ignored cat /x\n"
	want := []string{"first", "second", "third"}
	if got := SecretIDs(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("SecretIDs = %#v, want %#v", got, want)
	}
}

func TestSecretIDsBuildKitSemantics(t *testing.T) {
	text := "FROM alpine:3.22\n" +
		"RUN --mount=type=secret,target=/run/secrets/token cat /run/secrets/token\n" +
		"RUN --mount=type=secret,source=src-secret true\n" +
		"RUN --mount=Type=SECRET,ID=mixed true\n" +
		"RUN --mount=type=secret,id=chosen,source=ignored,target=/run/secrets/ignored true\n" +
		"RUN --mount=type=secret true\n"
	want := []string{"token", "src-secret", "mixed", "chosen", ""}
	if got := SecretIDs(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("SecretIDs = %#v, want %#v", got, want)
	}
}

func TestLogicalLines(t *testing.T) {
	text := "# syntax=docker/dockerfile:1\r\n" +
		"FROM alpine@sha256:aaaa AS base\n" +
		"RUN echo one \\\n" +
		"    && echo two\n" +
		"\n" +
		"  # indented comment\n" +
		"COPY --from=base /x /y\n" +
		"RUN trailing \\"
	want := []string{
		"FROM alpine@sha256:aaaa AS base",
		"RUN echo one && echo two",
		"COPY --from=base /x /y",
		"RUN trailing",
	}
	if got := LogicalLines(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("LogicalLines = %#v, want %#v", got, want)
	}
}
