/* Copyright © INFINI LTD. All rights reserved. */

package elastic

import (
	log "github.com/cihub/seelog"

	"infini.sh/framework/core/elastic"
	"infini.sh/framework/core/orm"
	"infini.sh/framework/modules/elastic/common"
)

// The cluster-management REST API (/easysearch/ CRUD) has moved to the
// dedicated, decoupled modules/easysearch package. This file keeps only the
// boot-time live-registration path, which still belongs here because it
// depends on the elasticsearch client factory (modules/elastic/common). It will
// move as part of the broader elasticsearch-module refactor.

// LoadClustersFromORM loads stored clusters, resolves credentials, and registers live clients.
//
// Credential references are resolved through the current ORM client before
// registration can replace it. Resolution errors are logged and registration continues.
func LoadClustersFromORM() {
	// Lightweight instances (e.g. agents) run without any ORM backend —
	// getHandler() panics when none is registered, and the agent's module
	// start order may also reach here before the backend registers. Nothing
	// to load in either case; skip quietly.
	if !orm.IsHandlerRegistered() {
		log.Debug("no ORM backend registered, skip loading clusters from ORM")
		return
	}
	ctx := orm.NewContext().DirectAccess()
	orm.WithModel(ctx, &elastic.ElasticsearchConfig{})
	res, err := orm.SearchV2(ctx, orm.NewQuery().Size(1000))
	if err != nil {
		log.Warnf("load clusters from ORM: %v", err)
		return
	}
	clusters, _, err := elastic.DecodeHits[elastic.ElasticsearchConfig](res)
	if err != nil {
		log.Warnf("load clusters from ORM: decode: %v", err)
		return
	}
	for _, cfg := range clusters {
		elastic.HydrateClusterSecrets(&cfg)
		if cfg.CredentialID != "" {
			auth, err := common.GetBasicAuth(&cfg)
			if err != nil {
				log.Errorf("cluster [%s] (%s): resolve credential [%s] failed: %v", cfg.ID, cfg.Name, cfg.CredentialID, err)
			} else {
				cfg.BasicAuth = auth
			}
		}
		if _, err := common.InitElasticInstance(cfg); err != nil {
			log.Warnf("cluster %s (%s): init failed: %v", cfg.ID, cfg.Name, err)
		}
	}
	log.Infof("loaded %d cluster(s) from ORM", len(clusters))
}
