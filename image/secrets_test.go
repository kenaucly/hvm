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
			image.Mounts{Stages: []string{"base"}}},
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
			image.Mounts{IDs: []string{"H", "I"}, Stages: []string{"base", "priv"}}},
		{"mount in the final unnamed stage",
			"FROM ubuntu AS base\nRUN --mount=type=secret,id=H echo\n" +
				"FROM base as priv\nRUN echo\n" +
				"FROM base\nCOPY --from=priv /x /x\nRUN --mount=type=secret,id=I echo\n",
			image.Mounts{IDs: []string{"H", "I"}, Stages: []string{"base"}, Unnamed: true}},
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, image.SecretMounts([]byte(tc.dockerfile)))
		})
	}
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
