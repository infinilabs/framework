/* Copyright © INFINI LTD. All rights reserved. */

package elastic

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	log "github.com/cihub/seelog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"infini.sh/framework/core/credential"
	"infini.sh/framework/core/elastic"
	"infini.sh/framework/core/keystore"
	"infini.sh/framework/core/model"
	"infini.sh/framework/core/orm"
	ucfg "infini.sh/framework/lib/go-ucfg"
	"infini.sh/framework/modules/elastic/common"
	"infini.sh/framework/modules/sqlite"
)

// TestLoadClustersFromORMCredentials checks credential resolution and replacement after resolution errors using SQLite and encrypted credentials.
func TestLoadClustersFromORMCredentials(t *testing.T) {
	// Startup initializes the keystore and ORM globally, so each run needs a fresh process.
	const processEnv = "FRAMEWORK_TEST_CLUSTER_CREDENTIALS"
	if os.Getenv(processEnv) != "1" {
		command := exec.Command(os.Args[0], "-test.run=^TestLoadClustersFromORMCredentials$")
		command.Env = append(os.Environ(), processEnv+"=1")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	t.Setenv(keystore.PathEnvKey, t.TempDir())

	handler := &sqlite.SQLiteORM{Config: sqlite.SQLiteConfig{
		Enabled: true,
		DBPath:  filepath.Join(t.TempDir(), "clusters.db"),
	}}
	require.NoError(t, handler.Open())
	t.Cleanup(func() { handler.Close() })
	require.NoError(t, handler.RegisterSchemaWithName(elastic.ElasticsearchConfig{}, "cluster"))
	require.NoError(t, handler.RegisterSchemaWithName(credential.Credential{}, "credential"))
	orm.Register(t.Name(), handler)

	cred := credential.Credential{
		Type: credential.BasicAuth,
		Payload: map[string]interface{}{
			credential.BasicAuth: map[string]interface{}{
				"username": "stored-user",
				"password": "stored-password",
			},
		},
	}
	cred.ID = "valid-credential"
	require.NoError(t, cred.Encode())
	require.NoError(t, handler.Create(nil, &cred))
	broken := cred
	broken.ID = "broken-credential"
	broken.Payload = map[string]interface{}{
		credential.BasicAuth: map[string]interface{}{
			"username": "stored-user",
			"password": "00",
		},
	}
	require.NoError(t, handler.Create(nil, &broken))
	withoutUsername := cred
	withoutUsername.ID = "missing-username-credential"
	withoutUsername.Payload = map[string]interface{}{
		credential.BasicAuth: map[string]interface{}{
			"password": cred.Payload[credential.BasicAuth].(map[string]interface{})["password"],
		},
	}
	require.NoError(t, handler.Create(nil, &withoutUsername))

	var logs bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndFormat(&logs, log.WarnLvl, "%Level %Msg%n")
	require.NoError(t, err)
	require.NoError(t, log.UseLogger(logger))
	t.Cleanup(logger.Close)

	cfg := elastic.ElasticsearchConfig{
		Name:         "system",
		Endpoint:     "http://cluster.invalid:9200",
		Distribution: elastic.Elasticsearch,
		Version:      "8.0.0",
		Enabled:      true,
		BasicAuth: &model.BasicAuth{
			Username: "bootstrap-user",
			Password: ucfg.SecretString("bootstrap-password"),
		},
	}
	cfg.ID = "system-cluster"
	stored := cfg
	stored.BasicAuth = nil

	for _, tc := range []struct {
		name         string
		credentialID string
		wantError    bool
	}{
		{name: "resolved", credentialID: cred.ID},
		{name: "decryption failure", credentialID: broken.ID, wantError: true},
		{name: "missing credential", credentialID: "missing-credential", wantError: true},
		{name: "missing username", credentialID: withoutUsername.ID, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := common.InitElasticInstance(cfg)
			require.NoError(t, err)

			stored.CredentialID = tc.credentialID
			require.NoError(t, handler.Save(nil, &stored))

			logs.Reset()
			LoadClustersFromORM()

			loaded := elastic.GetConfigNoPanic(cfg.ID)
			require.NotNil(t, loaded)
			assert.Contains(t, logs.String(), "Warn overwriting configuration for already registered cluster ["+cfg.ID+"]")
			if tc.wantError {
				assert.Nil(t, loaded.BasicAuth)
				assert.Contains(t, logs.String(), "Error cluster ["+cfg.ID+"] (system): resolve credential ["+tc.credentialID+"] failed:")
			} else {
				require.NotNil(t, loaded.BasicAuth)
				assert.Equal(t, "stored-user", loaded.BasicAuth.Username)
				assert.Equal(t, "stored-password", loaded.BasicAuth.Password.Get())
			}
		})
	}
}
