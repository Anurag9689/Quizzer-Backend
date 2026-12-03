package db

import (
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/glebarez/sqlite"
	"github.com/joho/godotenv"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"

	"OnlineQuizSystem/models"
)

var (
	DB           *gorm.DB
	activeDriver string
)

func ActiveDriver() string {
	return activeDriver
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

	var (
		database *gorm.DB
		err      error
	)

	switch driver {
	case "sqlite":
		database, err = gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			return nil, err
		}
		if sqlDB, dbErr := database.DB(); dbErr == nil {
			sqlDB.SetMaxOpenConns(1)
		}
		database.Exec("PRAGMA foreign_keys = ON;")
	case "mysql":
		database, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
		if err != nil {
			return nil, err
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
	log.Printf("✅ Connected to %s DB & AutoMigration complete!", driver)
	return database, nil
}
