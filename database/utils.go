package database

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// isValidThemeIdent matches the admin theme identifier allowlist ([A-Za-z0-9_-]+).
// review-2026-12-10
func isValidThemeIdent(theme string) bool {
	if theme == "" {
		return false
	}
	for _, r := range theme {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func GetPublicInfo() (map[string]interface{}, error) {
	cstPtr, err := config.GetManyAs[config.Legacy]()
	if err != nil {
		return nil, err
	}
	cst := *cstPtr

	all, allErr := config.GetAll()
	hasKey := func(k string) bool {
		if allErr != nil {
			return false
		}
		_, ok := all[k]
		return ok
	}

	// Apply defaults only when a key is missing.
	if !hasKey("sitename") {
		cst.Sitename = "wait"
	}
	if !hasKey("description") {
		cst.Description = "wait, a simple server monitoring tool."
	}
	if !hasKey("theme") {
		cst.Theme = "default"
	}
	if !hasKey("o_auth_provider") {
		cst.OAuthProvider = "github"
	}
	if !hasKey("record_enabled") {
		cst.RecordEnabled = true
	}
	if !hasKey("record_preserve_time") {
		cst.RecordPreserveTime = 720
	}
	if !hasKey("ping_record_preserve_time") {
		cst.PingRecordPreserveTime = 24
	}

	// Fallback defaults if we couldn't enumerate keys.
	if allErr != nil {
		if cst.Sitename == "" {
			cst.Sitename = "wait"
		}
		if cst.Description == "" {
			cst.Description = "wait, a simple server monitoring tool."
		}
	}

	// review-2026-12-10: validate theme identifier before touching filesystem paths
	// and drop unsafe custom_head/custom_body HTML in public info responses.
	if cst.Theme != "default" && !isValidThemeIdent(cst.Theme) {
		cst.Theme = "default"
	}
	if config.ValidateCustomHTML(cst.CustomHead) != nil {
		cst.CustomHead = ""
	}
	if config.ValidateCustomHTML(cst.CustomBody) != nil {
		cst.CustomBody = ""
	}

	db := dbcore.GetDBInstance()
	tc := models.ThemeConfiguration{}
	err = db.Model(&models.ThemeConfiguration{}).Where("short = ?", cst.Theme).First(&tc).Error
	if err != nil {
		tc.Data = "{}"
	}
	tc_data := gin.H{}
	err = json.Unmarshal([]byte(tc.Data), &tc_data)
	if err != nil {
		log.Printf("%v", err)
	}
	// Try to load theme declaration file and merge defaults for managed configuration
	// Theme declarations live in ./data/theme/<short>/wait-theme.json
	if cst.Theme != "" && cst.Theme != "default" && isValidThemeIdent(cst.Theme) {
		themeRoot, rootErr := filepath.Abs("./data/theme")
		themeConfigPath, pathErr := filepath.Abs(filepath.Join("./data/theme", cst.Theme, "wait-theme.json"))
		if rootErr == nil && pathErr == nil && strings.HasPrefix(themeConfigPath, themeRoot+string(filepath.Separator)) {
			if _, err := os.Stat(themeConfigPath); err == nil {
				b, err := os.ReadFile(themeConfigPath)
				if err == nil {
					var themeDecl struct {
						Configuration struct {
							Type string                                 `json:"type"`
							Data []models.ManagedThemeConfigurationItem `json:"data"`
						} `json:"configuration"`
					}
					if err := json.Unmarshal(b, &themeDecl); err == nil {
						if themeDecl.Configuration.Type == "managed" {
							for _, item := range themeDecl.Configuration.Data {
								if item.Key == "" {
									continue
								}
								// missing
								if _, exists := tc_data[item.Key]; !exists {
									var def any = item.Default
									// select
									if item.Type == "select" {
										if def == nil || def == "" {
											if item.Options != "" {
												opts := strings.Split(item.Options, ",")
												if len(opts) > 0 {
													def = strings.TrimSpace(opts[0])
												}
											}
										}
									}
									// number->0, string->"", switch->false
									if def == nil {
										switch item.Type {
										case "number":
											def = 0
										case "switch":
											def = false
										default:
											def = ""
										}
									}
									tc_data[item.Key] = def
								}
							}
						}
					}
				}
			}
		}
	}

	return gin.H{
		"sitename":                      cst.Sitename,
		"description":                   cst.Description,
		"custom_head":                   cst.CustomHead,
		"custom_body":                   cst.CustomBody,
		"oauth_enable":                  cst.OAuthEnabled,
		"oauth_provider":                cst.OAuthProvider,
		"disable_password_login":        cst.DisablePasswordLogin,
		"allow_cors":                    cst.AllowCors,
		"allow_external_exchange_rates": cst.AllowExternalExchangeRates,
		"record_enabled":                cst.RecordEnabled,
		"record_preserve_time":          cst.RecordPreserveTime,
		"ping_record_preserve_time":     cst.PingRecordPreserveTime,
		"private_site":                  cst.PrivateSite,
		"theme":                         cst.Theme,
		"theme_settings":                tc_data,
	}, nil
}
