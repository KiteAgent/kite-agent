package main

import (
	"fmt"
	"os"

	"kite-agent/internal/config"
)

// loadStartupConfig 在首次启动时创建配置模板，并输出引导或缺少密钥的警告。
func loadStartupConfig(path, projectDir string) (*config.Config, error) {
	cfg, res, err := config.Bootstrap(path, projectDir)
	if err != nil {
		return nil, err
	}
	if res.Created {
		fmt.Fprint(os.Stderr, config.FirstRunGuide(res))
	} else if res.APIKeyMissing {
		fmt.Fprint(os.Stderr, config.MissingKeyWarning(res))
	}
	return cfg, nil
}
