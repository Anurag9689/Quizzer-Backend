package db

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/joho/godotenv"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"OnlineQuizSystem/models"
)

var (
	DB           *gorm.DB
	activeDriver string

	initHooksMu sync.Mutex
	initHooks   []func()
)

func RegisterInitHook(fn func()) {
	if fn == nil {
		return
	}
	initHooksMu.Lock()
	initHooks = append(initHooks, fn)
	initHooksMu.Unlock()
}

func runInitHooks() {
	initHooksMu.Lock()
	hooks := append([]func(){}, initHooks...)
	initHooksMu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func ActiveDriver() string {
	return activeDriver
}

func envInt(key string, defVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defVal
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	return defVal
}

func resolveGormLogger() logger.Interface {
	lvl := logger.Error
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DB_LOG_LEVEL"))) {
	case "silent":
		lvl = logger.Silent
	case "warn":
		lvl = logger.Warn
	case "info":
		lvl = logger.Info
	}
	return logger.New(log.New(os.Stdout, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             500 * time.Millisecond,
		LogLevel:                  lvl,
		IgnoreRecordNotFoundError: true,
		Colorful:                  false,
	})
}

func Init() *gorm.DB {
	if err := godotenv.Load(); err != nil {
		log.Printf("⚠️ Warning: .env not loaded (%v); relying on process environment", err)
	}

	driver := strings.ToLower(strings.TrimSpace(os.Getenv("DB_DRIVER")))
	host := strings.TrimSpace(os.Getenv("DB_HOST"))

	if driver == "sqlite" || (driver == "" && host == "") {
		sqlitePath := strings.TrimSpace(os.Getenv("SQLITE_PATH"))
		if sqlitePath == "" {
			sqlitePath = "quizzer.db"
		}
		database, err := InitWithDSN("sqlite", sqlitePath)
		if err != nil {
			log.Fatalf("Failed to initialize SQLite database (%s): %v", sqlitePath, err)
		}
		return database
	}

	user := os.Getenv("DB_USER")
	pass := os.Getenv("DB_PASS")
	dbport := strings.TrimSpace(os.Getenv("DB_PORT"))
	if dbport == "" {
		dbport = "3306"
	}
	dbname := os.Getenv("DB_NAME")

	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?charset=utf8mb4&parseTime=True&loc=Local", user, pass, host, dbport, dbname)
	database, err := InitWithDSN("mysql", dsn)
	if err != nil {
		log.Fatalf("Failed to connect to MySQL database: %v", err)
	}
	return database
}

func InitWithDSN(driver, dsn string) (*gorm.DB, error) {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == "" {
		driver = "sqlite"
	}

	gormCfg := &gorm.Config{
		SkipDefaultTransaction: true,
		PrepareStmt:            true,
		Logger:                 resolveGormLogger(),
	}

	var (
		database *gorm.DB
		err      error
	)

	switch driver {
	case "sqlite":
		database, err = gorm.Open(sqlite.Open(dsn), gormCfg)
		if err != nil {
			return nil, err
		}
		if sqlDB, dbErr := database.DB(); dbErr == nil {
			// Pure-Go sqlite serializes writes safely with a single connection.
			sqlDB.SetMaxOpenConns(1)
		}
		for _, pragma := range []string{
			"PRAGMA foreign_keys = ON;",
			"PRAGMA journal_mode = WAL;",
			"PRAGMA synchronous = NORMAL;",
			"PRAGMA busy_timeout = 5000;",
			"PRAGMA temp_store = MEMORY;",
			"PRAGMA cache_size = -64000;",
		} {
			database.Exec(pragma)
		}
	case "mysql":
		database, err = gorm.Open(mysql.Open(dsn), gormCfg)
		if err != nil {
			return nil, err
		}
		if sqlDB, dbErr := database.DB(); dbErr == nil {
			maxOpen := envInt("DB_MAX_OPEN_CONNS", 200)
			maxIdle := envInt("DB_MAX_IDLE_CONNS", 100)
			if maxIdle > maxOpen {
				maxIdle = maxOpen
			}
			sqlDB.SetMaxOpenConns(maxOpen)
			sqlDB.SetMaxIdleConns(maxIdle)
			sqlDB.SetConnMaxLifetime(5 * time.Minute)
			sqlDB.SetConnMaxIdleTime(2 * time.Minute)
		}
	default:
		return nil, fmt.Errorf("unsupported DB_DRIVER %q (expected 'sqlite' or 'mysql')", driver)
	}

	if err := database.AutoMigrate(
		&models.User{},
		&models.UserDetails{},
		&models.QuizEvent{},
		&models.EventResult{},
		&models.MediaAsset{},
		&models.AuditLog{},
		&models.QuestionBankItem{},
	); err != nil {
		return nil, fmt.Errorf("automigration failed: %w", err)
	}

	DB = database
	activeDriver = driver
	runInitHooks()
	log.Printf("✅ Connected to %s DB & AutoMigration complete!", driver)
	return database, nil
}
