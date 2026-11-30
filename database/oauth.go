package database

import (
	"fmt"
	"log"

	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

// OIDC 配置的读写：addition 可能包含 IdP 凭据，落库加密、读取解密，
// 见 oidc_secret.go（review-2026-10-25 N06）。

func GetAllOidcConfigs() []models.OidcProvider {
	db := dbcore.GetDBInstance()
	var result []models.OidcProvider
	if err := db.Find(&result).Error; err != nil {
		return nil
	}
	for i := range result {
		addition, err := decryptOidcAddition(result[i].Addition)
		if err != nil {
			// 解密失败按不可用处理：不返回密文/半截内容，避免调用方误用。
			log.Printf("[database] decrypt oidc config %q failed: %v", result[i].Name, err)
			result[i].Addition = "{}"
			continue
		}
		result[i].Addition = addition
	}
	return result
}

func GetOidcConfigByName(name string) (*models.OidcProvider, error) {
	db := dbcore.GetDBInstance()
	var config models.OidcProvider
	if err := db.Where("name = ?", name).First(&config).Error; err != nil {
		return nil, err
	}
	addition, err := decryptOidcAddition(config.Addition)
	if err != nil {
		return nil, fmt.Errorf("decrypt oidc config %q: %w", name, err)
	}
	config.Addition = addition
	return &config, nil
}

func SaveOidcConfig(config *models.OidcProvider) error {
	db := dbcore.GetDBInstance()
	encrypted, err := encryptOidcAddition(config.Addition)
	if err != nil {
		return fmt.Errorf("encrypt oidc config: %w", err)
	}
	// 不修改调用方结构体：SetOidcProvider 保存后还要用明文 addition 调
	// oauth.LoadProvider，此处若写回密文会让 provider 加载失败。
	stored := *config
	stored.Addition = encrypted
	if err := db.Save(&stored).Error; err != nil {
		return err
	}
	return nil
}
