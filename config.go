package main

import (
	"fmt"
	"os"

	"github.com/go-pkgz/lgr"
	"gopkg.in/yaml.v3"
)

// ServerConfig represents the server configuration
type ServerConfig struct {
	SecureCookies bool            `yaml:"securecookies"`
	EnableXSRF    bool            `yaml:"enablexsrf"`
	SecretKey     string          `yaml:"secretkey"`
	ServerPort    int             `yaml:"serverport"`
	SeedPassword  string          `yaml:"seedpassword"`
	EmailSMTP     string          `yaml:"emailsmtp"`
	PasswordSMTP  string          `yaml:"passwordsmtp"`
	Server        bool            `yaml:"server"` // server is true if the server is running on the server
	Production    bool            `yaml:"production"`
	Providers     ProvidersConfig `yaml:"providers"`
	DBPath        string          `yaml:"dbpath"` // bbolt file; defaults to fl.db
}

// defaultSecretKey only makes local runs work without a config file. Anyone
// who knew it could sign their own login tokens, so a deployed server must
// set its own.
const defaultSecretKey = "secret"

// Validate refuses settings that are unsafe on test or prod.
func (c ServerConfig) Validate() error {
	if !c.Server {
		return nil
	}
	if c.SecretKey == "" || c.SecretKey == defaultSecretKey {
		return fmt.Errorf("secretkey in flcfg.yml must be set to a private value when server is true")
	}
	return nil
}

// LoadConfig loads the server configuration from the YAML file
func LoadConfig() ServerConfig {
	config := ServerConfig{
		SecretKey:    defaultSecretKey,
		ServerPort:   8080,
		SeedPassword: "123qwe",
		EmailSMTP:    "qq@qq.com",
		PasswordSMTP: "123qwe",
		Production:   false,
		DBPath:       "fl.db",
	}

	yamlFile, err := os.ReadFile("./flcfg.yml")
	if err != nil {
		lgr.Printf("ERROR cannot load config %v", err)
		return config
	}

	err = yaml.Unmarshal(yamlFile, &config)
	if err != nil {
		lgr.Printf("ERROR cannot decode config %v", err)
	}

	return config
}

const (
	prodURL  = "https://flow.ubuck.org"
	testURL  = "https://flow-test.ubuck.org"
	localDev = "http://localhost:3000"
)

// BackendURL is the public address of this server, used for OAuth callbacks.
func (c ServerConfig) BackendURL() string {
	if !c.Server {
		return fmt.Sprintf("http://localhost:%d", c.ServerPort)
	}
	if c.Production {
		return prodURL
	}
	return testURL
}

// FrontendURL is where the web app is served; users are sent back here after sign-in.
func (c ServerConfig) FrontendURL() string {
	if !c.Server {
		return localDev
	}
	if c.Production {
		return prodURL
	}
	return testURL
}
