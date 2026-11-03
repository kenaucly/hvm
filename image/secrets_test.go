package image_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
)

func TestSecretMounts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dockerfile string
		want       image.Mounts
	}{
		{"id in an unnamed stage",
			"FROM ubuntu\nRUN --mount=type=secret,id=A echo\n",
			image.Mounts{IDs: []string{"A"}, Unnamed: true}},
		{"base name of target",
			"FROM ubuntu\nRUN --mount=type=secret,target=/run/secrets/B echo\n",
			image.Mounts{IDs: []string{"B"}, Unnamed: true}},
		{"base name of dst",
			"FROM ubuntu\nRUN --mount=type=secret,dst=/x/C echo\n",
			image.Mounts{IDs: []string{"C"}, Unnamed: true}},
		{"continuation",
			"FROM ubuntu\nRUN --network=none \\\n    --mount=type=secret,id=D echo\n",
			image.Mounts{IDs: []string{"D"}, Unnamed: true}},
		{"comment line",
			"FROM ubuntu\n# RUN --mount=type=secret,id=E echo\nRUN echo\n",
			image.Mounts{}},
		{"lower-case keyword",
			"FROM ubuntu\nrun --mount=type=secret,id=F echo\n",
			image.Mounts{IDs: []string{"F"}, Unnamed: true}},
		{"cache mount",
			"FROM ubuntu\nRUN --mount=type=cache,target=/c echo\n",
			image.Mounts{}},
		{"secret without id or target",
			"FROM ubuntu\nRUN --mount=type=secret echo\n",
			image.Mounts{Unnamed: true}},
		{"secret without id in a named stage",
			"FROM ubuntu AS base\nRUN --mount=type=secret,required echo\n",
			image.Mounts{Stages: []string{"base"}, Unnamed: true}},
		{"double-quoted mount value",
			"FROM ubuntu\nRUN --mount=\"type=secret,id=X\" cmd\n",
			image.Mounts{IDs: []string{"X"}, Unnamed: true}},
		{"single-quoted mount value",
			"FROM ubuntu\nRUN --mount='type=secret,id=X' cmd\n",
			image.Mounts{IDs: []string{"X"}, Unnamed: true}},
		{"quoted pair and quoted value",
			"FROM ubuntu\nRUN --mount=type=secret,\"id=P\" --mount=type=secret,id='Q' cmd\n",
			image.Mounts{IDs: []string{"P", "Q"}, Unnamed: true}},
		{"base name of destination",
			"FROM ubuntu\nRUN --mount=type=secret,destination=/run/secrets/Y cmd\n",
			image.Mounts{IDs: []string{"Y"}, Unnamed: true}},
		{"src",
			"FROM ubuntu\nRUN --mount=type=secret,src=Z cmd\n",
			image.Mounts{IDs: []string{"Z"}, Unnamed: true}},
		{"source",
			"FROM ubuntu\nRUN --mount=type=secret,source=Z cmd\n",
			image.Mounts{IDs: []string{"Z"}, Unnamed: true}},
		{"src before the base name of target",
			"FROM ubuntu\nRUN --mount=type=secret,target=/run/secrets/B,src=A cmd\n",
			image.Mounts{IDs: []string{"A"}, Unnamed: true}},
		{"comment line inside a continuation",
			"FROM ubuntu\nRUN --network=none \\\n# --mount=type=secret,id=E \\\necho\n",
			image.Mounts{}},
		{"same id twice",
			"FROM ubuntu\nRUN --mount=type=secret,id=G echo\nRUN --mount=type=secret,id=G echo\n",
			image.Mounts{IDs: []string{"G"}, Unnamed: true}},
		{"named stages",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=H echo\n" +
				"FROM base as priv\nRUN --mount=type=secret,id=I echo\n" +
				"FROM base\nCOPY --from=priv /x /x\n",
			image.Mounts{IDs: []string{"H", "I"}, Stages: []string{"base", "priv"}, Unnamed: true}},
		{"mount in the final unnamed stage",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=H echo\n" +
				"FROM base as priv\nRUN echo\n" +
				"FROM base\nCOPY --from=priv /x /x\nRUN --mount=type=secret,id=I echo\n",
			image.Mounts{IDs: []string{"H", "I"}, Stages: []string{"base", "priv"}, Unnamed: true}},
		{"sorted by bytes",
			"FROM ubuntu\nRUN --mount=type=secret,id=b --mount=type=secret,id=A echo\n",
			image.Mounts{IDs: []string{"A", "b"}, Unnamed: true}},
		{"heredoc body with a python from as",
			"FROM ubuntu\nRUN python3 <<EOF\nfrom os import path as p\nEOF\n" +
				"RUN --mount=type=secret,id=T cmd\n",
			image.Mounts{IDs: []string{"T"}, Unnamed: true}},
		{"heredoc body with a secret mount",
			"FROM ubuntu\nRUN sh <<EOF\nRUN --mount=type=secret,id=X echo\nEOF\n",
			image.Mounts{}},
		{"mount on the heredoc instruction",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=T python3 <<EOF\nfrom os import path as p\nEOF\n",
			image.Mounts{IDs: []string{"T"}, Stages: []string{"base"}}},
		{"heredoc after a continuation",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=V \\\n    sh <<EOF\nFROM x AS y\nEOF\n" +
				"RUN --mount=type=secret,id=W echo\n",
			image.Mounts{IDs: []string{"V", "W"}, Stages: []string{"base"}}},
		{"two heredocs, chomped and quoted",
			"FROM ubuntu AS base\nRUN <<-'A' <<\"B\"\n\techo \\\n\tA\n" +
				"# --mount=type=secret,id=X\nFROM y AS z\nB\n" +
				"RUN --mount=type=secret,id=U echo\n",
			image.Mounts{IDs: []string{"U"}, Stages: []string{"base"}}},
		{"heredoc marker inside double quotes",
			"FROM ubuntu\nRUN echo \"a <<b\"\nRUN --mount=type=secret,id=T cmd\n" +
				"FROM ubuntu AS base\nRUN --mount=type=secret,id=S cmd\n",
			image.Mounts{IDs: []string{"S", "T"}, Stages: []string{"base"}, Unnamed: true}},
		{"heredoc marker inside single quotes before a real one",
			"FROM ubuntu\nRUN echo 'x <<y' <<EOF\nFROM a AS b\nEOF\n" +
				"RUN --mount=type=secret,id=T cmd\n",
			image.Mounts{IDs: []string{"T"}, Unnamed: true}},
		{"escaped quote before a heredoc marker",
			"FROM ubuntu\nRUN echo \\\" <<EOF\nFROM a AS b\nEOF\n" +
				"RUN --mount=type=secret,id=T cmd\n",
			image.Mounts{IDs: []string{"T"}, Unnamed: true}},
		{"closure through from and copy",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=H echo\n" +
				"FROM base AS priv\nRUN --mount=type=secret,id=I echo\n" +
				"FROM ubuntu AS final\nCOPY --from=priv /x /x\n",
			image.Mounts{IDs: []string{"H", "I"}, Stages: []string{"base", "final", "priv"}}},
		{"a stage that neither mounts nor copies stays out",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS builder\nRUN echo\n" +
				"FROM ubuntu AS final\nCOPY --from=builder /b /b\nCOPY --from=tokens /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"final", "tokens"}}},
		{"transitive",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS mid\nCOPY --from=tokens /t /t\n" +
				"FROM ubuntu AS final\nCOPY --from=mid /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"final", "mid", "tokens"}}},
		{"from on a bind mount",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS final\nRUN --mount=type=bind,from=tokens,source=/t,target=/t cat /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"final", "tokens"}}},
		{"by index",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS final\nCOPY --from=0 /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"final", "tokens"}}},
		{"name matched without case",
			"FROM ubuntu AS Tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS final\nCOPY --from=tokens /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"Tokens", "final"}}},
		{"image reference ignored",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS final\nCOPY --from=docker.io/library/busybox /bin/sh /sh\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"tokens"}}},
		{"unresolvable reference outside the closure",
			"ARG BASE=ubuntu\nFROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM $BASE AS final\nCOPY --from=${STAGE} /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"tokens"}, Unnamed: true}},
		{"unresolvable reference inside the closure",
			"ARG BASE=ubuntu\nFROM $BASE AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu AS final\nCOPY --from=tokens /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"final", "tokens"}}},
		{"unresolvable reference without a mount",
			"ARG BASE=ubuntu\nFROM $BASE\nRUN echo\n",
			image.Mounts{}},
		{"unnamed stage in the closure",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM ubuntu\nCOPY --from=tokens /t /t\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"tokens"}, Unnamed: true}},
		{"unnamed child stage",
			"FROM ubuntu AS tokens\nRUN --mount=type=secret,id=A echo\n" +
				"FROM tokens\nRUN echo\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"tokens"}, Unnamed: true}},
		{"image named as",
			"FROM as AS x\nRUN --mount=type=secret,id=A echo\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"x"}}},
		{"quoted pair and quoted target",
			"FROM ubuntu AS s\nRUN --mount=type=secret,\"id=A\",target=\"/run/x\" echo\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"s"}}},
		{"quotes spanning two pairs",
			"FROM ubuntu AS s\nRUN --mount=type=secret,id=\"A,target=/x\" echo\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"s"}}},
		{"escaped quote kept",
			"FROM ubuntu AS s\nRUN --mount=type=secret,id=A\\\"B echo\n",
			image.Mounts{IDs: []string{"A\"B"}, Stages: []string{"s"}}},
		{"vertical tab and form feed",
			"FROM ubuntu AS s\nRUN\v--mount=type=secret,id=A\fecho\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"s"}}},
		{"no-break space",
			"FROM ubuntu AS s\nRUN --mount=type=secret,id=A\u00a0echo\n",
			image.Mounts{IDs: []string{"A"}, Stages: []string{"s"}}},
		{"ssh id",
			"FROM ubuntu AS s\nRUN --mount=type=ssh,id=DEPLOY_KEY ssh-add -l\n",
			image.Mounts{SSH: []string{"DEPLOY_KEY"}, Stages: []string{"s"}}},
		{"ssh without id",
			"FROM ubuntu AS s\nRUN --mount=type=ssh ssh-add -l\n",
			image.Mounts{SSH: []string{"default"}, Stages: []string{"s"}}},
		{"ssh and secret",
			"FROM ubuntu AS s\nRUN --mount=type=ssh,id=K --mount=type=secret,id=A echo\n",
			image.Mounts{IDs: []string{"A"}, SSH: []string{"K"}, Stages: []string{"s"}}},
		{"ssh in an unnamed stage",
			"FROM ubuntu\nRUN --mount=type=ssh,id=K echo\n",
			image.Mounts{SSH: []string{"K"}, Unnamed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, image.SecretMounts([]byte(tc.dockerfile)))
		})
	}
}

func TestMounted(t *testing.T) {
	assert.Nil(t, image.Mounts{}.Mounted())
	assert.Equal(t, []string{"A", "b"}, image.Mounts{IDs: []string{"b"}, SSH: []string{"A", "b"}}.Mounted())
}

func TestSecretsDigest(t *testing.T) {
	assert.Equal(t, "", image.SecretsDigest(nil, nil))
	assert.Equal(t, "", image.SecretsDigest([]string{"A"}, nil))

	one := image.SecretsDigest([]string{"A"}, map[string][]byte{"A": []byte("one")})
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, one)
	sum := sha256.Sum256([]byte("A\x00one\n"))
	assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), one)

	assert.NotEqual(t, one, image.SecretsDigest([]string{"A"}, map[string][]byte{"A": []byte("two")}))
	assert.NotEqual(t, one, image.SecretsDigest([]string{"B"}, map[string][]byte{"B": []byte("one")}))
	assert.NotEqual(t, one, image.SecretsDigest([]string{"A", "C"}, map[string][]byte{"A": []byte("one"), "C": []byte("three")}))

	assert.Equal(t, one, image.SecretsDigest([]string{"A"}, map[string][]byte{"A": []byte("one"), "Z": []byte("zed")}))
	assert.Equal(t, one, image.SecretsDigest([]string{"A", "M"}, map[string][]byte{"A": []byte("one")}))
}
