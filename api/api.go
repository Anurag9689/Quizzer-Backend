package api

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/utils"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/datatypes"
)

type RegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Role     string `json:"role"` // admin, teacher, student
	FullName string `json:"full_name"`
	Otp      string `json:"otp"`
	AdminKey string `json:"admin_key"`
}

type registerEntry struct {
	Req       RegisterRequest
	ExpiresAt time.Time
}

type VerifyEmailRequest struct {
	Email string `json:"email"`
	OTP   string `json:"otp"`
}

type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type ForgotPasswordRequest struct {
	Email string `json:"email"`
}

type ChangePasswordRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Otp      string `json:"otp"`
}

type passwordResetEntry struct {
	Email     string
	Otp       string
	ExpiresAt time.Time
}

var (
	otpMu                  sync.Mutex
	newRegisterStore       = make(map[string]registerEntry)
	passwordForgottenStore = make(map[string]passwordResetEntry)
)

func generateSecureOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func signJWT(user models.User) (string, error) {
	secret := os.Getenv("SECRET_KEY")
	if secret == "" {
		return "", fmt.Errorf("server SECRET_KEY is not configured")
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"id":   user.ID,
		"role": user.UserType,
		"exp":  time.Now().Add(24 * time.Hour).Unix(),
	})
	return token.SignedString([]byte(secret))
}

func requireAdmin(w http.ResponseWriter, r *http.Request) (*models.User, bool) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return nil, false
	}
	if user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: admin privileges required")
		return nil, false
	}
	return user, true
}

func RegisterHandler(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid input JSON")
		return
	}

	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	req.Role = strings.TrimSpace(strings.ToLower(req.Role))
	req.FullName = strings.TrimSpace(req.FullName)

	if req.Email == "" || !strings.Contains(req.Email, "@") {
		utils.WriteError(w, http.StatusBadRequest, "Valid email is required")
		return
	}
	if len(req.Password) < 6 {
		utils.WriteError(w, http.StatusBadRequest, "Password must be at least 6 characters")
		return
	}
	if req.Role != "admin" && req.Role != "teacher" && req.Role != "student" {
		utils.WriteError(w, http.StatusPreconditionFailed,
			fmt.Sprintf("Role '%s' is not valid. Must be admin, teacher, or student.", req.Role))
		return
	}
	if req.Role == "admin" {
		adminKey := strings.TrimSpace(os.Getenv("ADMIN_KEY"))
		if adminKey == "" || req.AdminKey != adminKey {
			utils.WriteError(w, http.StatusForbidden, "Invalid admin registration key")
			return
		}
	}

	var existing models.User
	if err := db.DB.Unscoped().Where("email = ?", req.Email).First(&existing).Error; err == nil {
		utils.WriteError(w, http.StatusConflict, "User with this email already exists")
		return
	}

	otp, err := generateSecureOTP()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to generate verification OTP")
		return
	}
	req.Otp = otp

	otpMu.Lock()
	newRegisterStore[req.Email] = registerEntry{
		Req:       req,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	otpMu.Unlock()

	if strings.EqualFold(strings.TrimSpace(os.Getenv("SEND_OTP_FLAG")), "yes") {
		if err := utils.SendOtpEmail(req.Email, otp, "Your OTP for Email Verification from Online Quiz System"); err != nil {
			log.Println("Failed to send OTP email:", err)
			utils.WriteError(w, http.StatusBadGateway, "Unable to send OTP email")
			return
		}
		utils.WriteJSON(w, http.StatusOK, map[string]string{
			"message": "Verification OTP sent to email",
		})
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{
		"message": "Verification OTP generated",
		"otp":     otp,
	})
}

func VerifyEmailHandler(w http.ResponseWriter, r *http.Request) {
	var req VerifyEmailRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid input JSON")
		return
	}

	email := strings.TrimSpace(strings.ToLower(req.Email))
	otp := strings.TrimSpace(req.OTP)
	if email == "" || otp == "" {
		utils.WriteError(w, http.StatusUnauthorized, "Invalid OTP or Email")
		return
	}

	otpMu.Lock()
	entry, exists := newRegisterStore[email]
	valid := exists && time.Now().Before(entry.ExpiresAt) && entry.Req.Otp != "" && otp == entry.Req.Otp
	if valid {
		delete(newRegisterStore, email)
	}
	otpMu.Unlock()

	if !valid {
		utils.WriteError(w, http.StatusUnauthorized, "Invalid or expired OTP")
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(entry.Req.Password), bcrypt.DefaultCost)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Internal error hashing password")
		return
	}

	fullName := entry.Req.FullName
	if fullName == "" {
		fullName = strings.Split(entry.Req.Email, "@")[0]
	}

	user := models.User{
		Email:    entry.Req.Email,
		Password: string(hashedPassword),
		UserType: entry.Req.Role,
		UserDetails: models.UserDetails{
			FullName: fullName,
		},
	}

	if err := db.DB.Create(&user).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "User already exists or DB error")
		return
	}

	tokenString, err := signJWT(user)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Token generation failed: "+err.Error())
		return
	}

	_ = db.DB.Preload("UserDetails").First(&user, user.ID).Error

	utils.WriteJSON(w, http.StatusCreated, map[string]any{
		"token": tokenString,
		"user":  user,
	})
}

func LoginHandler(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid input JSON")
		return
	}

	email := strings.TrimSpace(strings.ToLower(req.Email))
	var user models.User
	if err := db.DB.Preload("UserDetails").Where("email = ?", email).First(&user).Error; err != nil {
		utils.WriteError(w, http.StatusUnauthorized, "Invalid email or password")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)); err != nil {
		utils.WriteError(w, http.StatusUnauthorized, "Invalid email or password")
		return
	}

	tokenString, err := signJWT(user)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Token generation failed: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"token": tokenString,
		"user":  user,
	})
}

func ForgotPasswordHandler(w http.ResponseWriter, r *http.Request) {
	var req ForgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusUnprocessableEntity, "Invalid request body")
		return
	}

	email := strings.TrimSpace(strings.ToLower(req.Email))
	var user models.User
	if err := db.DB.Where("email = ?", email).First(&user).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, fmt.Sprintf("User with email '%s' does not exist", email))
		return
	}

	otp, err := generateSecureOTP()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to generate reset OTP")
		return
	}

	otpMu.Lock()
	passwordForgottenStore[user.Email] = passwordResetEntry{
		Email:     user.Email,
		Otp:       otp,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	otpMu.Unlock()

	if strings.EqualFold(strings.TrimSpace(os.Getenv("SEND_OTP_FLAG")), "yes") {
		if err := utils.SendOtpEmail(email, otp, "Your OTP for password reset from Online Quiz System"); err != nil {
			log.Println("Failed to send reset OTP email:", err)
			utils.WriteError(w, http.StatusBadGateway, "Unable to send OTP email")
			return
		}
		utils.WriteJSON(w, http.StatusOK, map[string]string{
			"message": "Forgot password OTP sent to email",
		})
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{
		"message": "Password reset OTP generated",
		"otp":     otp,
	})
}

func ChangePasswordHandler(w http.ResponseWriter, r *http.Request) {
	var req ChangePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusUnprocessableEntity, "Invalid request body")
		return
	}

	email := strings.TrimSpace(strings.ToLower(req.Email))
	otp := strings.TrimSpace(req.Otp)
	if len(req.Password) < 6 {
		utils.WriteError(w, http.StatusBadRequest, "New password must be at least 6 characters")
		return
	}

	var user models.User
	if err := db.DB.Where("email = ?", email).First(&user).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, fmt.Sprintf("User with email '%s' does not exist", email))
		return
	}

	otpMu.Lock()
	entry, exists := passwordForgottenStore[user.Email]
	valid := exists && time.Now().Before(entry.ExpiresAt) && entry.Otp != "" && otp != "" && otp == entry.Otp
	if valid {
		delete(passwordForgottenStore, user.Email)
	}
	otpMu.Unlock()

	if !valid {
		utils.WriteError(w, http.StatusUnauthorized, "Invalid or expired OTP")
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Internal error: "+err.Error())
		return
	}

	if err := db.DB.Model(&user).Update("password", string(hashedPassword)).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to update password")
		return
	}
	utils.InvalidateUserCache(user.ID)

	utils.WriteJSON(w, http.StatusOK, map[string]string{
		"message": "Password is successfully changed.",
	})
}

// ######################################## Current User Profile ########################################

func RetrieveCurrentUserProfileHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	utils.WriteJSON(w, http.StatusOK, user)
}

func UpdateCurrentUserProfileHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	var req struct {
		FullName     *string         `json:"full_name"`
		Profession   *string         `json:"profession"`
		BriefIntro   *string         `json:"brief_intro"`
		ProfileImage *string         `json:"profile_image"`
		Department   *string         `json:"department"`
		ExtraInfo    *datatypes.JSON `json:"extra_json_info"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	var details models.UserDetails
	findErr := db.DB.Where("user_id = ?", user.ID).First(&details).Error
	if findErr != nil {
		fullName := strings.Split(user.Email, "@")[0]
		if req.FullName != nil && strings.TrimSpace(*req.FullName) != "" {
			fullName = strings.TrimSpace(*req.FullName)
		}
		details = models.UserDetails{
			UserID:        user.ID,
			FullName:      fullName,
			Profession:    req.Profession,
			BriefIntro:    req.BriefIntro,
			ProfileImage:  req.ProfileImage,
			Department:    req.Department,
			ExtraInfoJson: req.ExtraInfo,
		}
		if err := db.DB.Create(&details).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to create profile details")
			return
		}
	} else {
		updates := map[string]any{}
		if req.FullName != nil && strings.TrimSpace(*req.FullName) != "" {
			updates["full_name"] = strings.TrimSpace(*req.FullName)
		}
		if req.Profession != nil {
			updates["profession"] = req.Profession
		}
		if req.BriefIntro != nil {
			updates["brief_intro"] = req.BriefIntro
		}
		if req.ProfileImage != nil {
			updates["profile_image"] = req.ProfileImage
		}
		if req.Department != nil {
			updates["department"] = req.Department
		}
		if req.ExtraInfo != nil {
			updates["extra_info_json"] = req.ExtraInfo
		}
		if len(updates) > 0 {
			if err := db.DB.Model(&details).Updates(updates).Error; err != nil {
				utils.WriteError(w, http.StatusInternalServerError, "Failed to update profile details")
				return
			}
		}
	}

	utils.InvalidateUserCache(user.ID)

	var refreshed models.User
	_ = db.DB.Preload("UserDetails").First(&refreshed, user.ID).Error
	utils.WriteJSON(w, http.StatusOK, refreshed)
}

/* ######################################## USER MODEL FUNCTIONS ######################################## */

func CreateUserHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdmin(w, r)
	if !ok {
		return
	}

	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		UserType string `json:"user_type"`
		FullName string `json:"full_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	req.UserType = strings.TrimSpace(strings.ToLower(req.UserType))
	req.FullName = strings.TrimSpace(req.FullName)
	if req.Email == "" || len(req.Password) < 6 {
		utils.WriteError(w, http.StatusBadRequest, "Valid email and password (min 6 chars) are required")
		return
	}
	if req.UserType != "admin" && req.UserType != "teacher" && req.UserType != "student" {
		utils.WriteError(w, http.StatusBadRequest, "Invalid user_type (admin, teacher, student)")
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Error hashing password")
		return
	}

	fullName := req.FullName
	if fullName == "" {
		fullName = strings.Split(req.Email, "@")[0]
	}

	newUser := models.User{
		Email:    req.Email,
		Password: string(hashedPassword),
		UserType: req.UserType,
		UserDetails: models.UserDetails{
			FullName: fullName,
		},
	}

	if err := db.DB.Create(&newUser).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create user: "+err.Error())
		return
	}

	utils.RecordAudit(adminUser, "admin.user_create", "user", newUser.ID, map[string]any{
		"email":     newUser.Email,
		"user_type": newUser.UserType,
	})

	utils.WriteJSON(w, http.StatusCreated, newUser)
}

func RetrieveUserListHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	query := db.DB.Preload("UserDetails").Preload("QuizEvents").Preload("EventResults")
	if strings.EqualFold(r.URL.Query().Get("include_deleted"), "true") {
		query = query.Unscoped()
	}

	var users []models.User
	if err := query.Order("id ASC").Find(&users).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Could not fetch users")
		return
	}

	utils.WriteJSON(w, http.StatusOK, users)
}

func RetrieveUserDetailHandler(w http.ResponseWriter, r *http.Request) {
	caller, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	if caller.UserType != "admin" && caller.ID != uint(id) {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var user models.User
	if err := db.DB.Preload("UserDetails").Preload("QuizEvents").Preload("EventResults").First(&user, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "User not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, user)
}

func UpdateUserPatchHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdmin(w, r)
	if !ok {
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, hasRestore := updates["deleted_at"]; hasRestore {
		var user models.User
		if err := db.DB.Unscoped().First(&user, id).Error; err != nil {
			utils.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		if err := db.DB.Unscoped().Model(&user).Update("deleted_at", nil).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to restore user")
			return
		}
		delete(updates, "deleted_at")
	}

	allowed := map[string]any{}
	if emailVal, ok := updates["email"].(string); ok && strings.TrimSpace(emailVal) != "" {
		allowed["email"] = strings.TrimSpace(strings.ToLower(emailVal))
	}
	if roleVal, ok := updates["user_type"].(string); ok {
		roleVal = strings.TrimSpace(strings.ToLower(roleVal))
		if roleVal != "admin" && roleVal != "teacher" && roleVal != "student" {
			utils.WriteError(w, http.StatusBadRequest, "Invalid user_type")
			return
		}
		allowed["user_type"] = roleVal
	}
	if passVal, ok := updates["password"].(string); ok && passVal != "" {
		if len(passVal) < 6 {
			utils.WriteError(w, http.StatusBadRequest, "Password must be at least 6 characters")
			return
		}
		hashed, hashErr := bcrypt.GenerateFromPassword([]byte(passVal), bcrypt.DefaultCost)
		if hashErr != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Error hashing password")
			return
		}
		allowed["password"] = string(hashed)
	}

	if len(allowed) > 0 {
		if err := db.DB.Model(&models.User{}).Where("id = ?", id).Updates(allowed).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to update user")
			return
		}
	}

	utils.InvalidateUserCache(uint(id))
	utils.RecordAudit(adminUser, "admin.user_update", "user", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "User updated successfully"})
}

func SoftDeleteUserHandler(w http.ResponseWriter, r *http.Request) {
	admin, ok := requireAdmin(w, r)
	if !ok {
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}
	if admin.ID == uint(id) {
		utils.WriteError(w, http.StatusBadRequest, "Admins cannot delete their own active account")
		return
	}

	if err := db.DB.Delete(&models.User{}, id).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete user")
		return
	}

	utils.InvalidateUserCache(uint(id))
	utils.RecordAudit(admin, "admin.user_delete", "user", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "User soft-deleted successfully"})
}

/* ######################################## USER DETAIL MODEL FUNCTIONS ######################################## */

func CreateUserDetailsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	var newUserDetails models.UserDetails
	if err := json.NewDecoder(r.Body).Decode(&newUserDetails); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if newUserDetails.UserID != 0 {
		var targetUser models.User
		if err := db.DB.First(&targetUser, newUserDetails.UserID).Error; err != nil {
			utils.WriteError(w, http.StatusNotFound, "Referenced user not found")
			return
		}
	}

	if err := db.DB.Create(&newUserDetails).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create userDetail: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusCreated, newUserDetails)
}

func RetrieveUserDetailsListHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	var listUserDetails []models.UserDetails
	if err := db.DB.Find(&listUserDetails).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Could not fetch list of userDetails")
		return
	}

	utils.WriteJSON(w, http.StatusOK, listUserDetails)
}

func RetrieveUserDetailsDetailHandler(w http.ResponseWriter, r *http.Request) {
	caller, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var userDetails models.UserDetails
	if err := db.DB.First(&userDetails, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "UserDetails not found")
		return
	}

	if caller.UserType != "admin" && userDetails.UserID != caller.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	utils.WriteJSON(w, http.StatusOK, userDetails)
}

func UpdateUserDetailsPatchHandler(w http.ResponseWriter, r *http.Request) {
	caller, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var existing models.UserDetails
	if err := db.DB.Unscoped().First(&existing, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "UserDetails not found")
		return
	}

	if caller.UserType != "admin" && existing.UserID != caller.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, ok := updates["deleted_at"]; ok && caller.UserType == "admin" {
		if err := db.DB.Unscoped().Model(&existing).Update("deleted_at", nil).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to restore userDetails")
			return
		}
		delete(updates, "deleted_at")
	}

	delete(updates, "id")
	delete(updates, "user_id")

	if len(updates) > 0 {
		if err := db.DB.Model(&models.UserDetails{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to update userDetails")
			return
		}
	}

	utils.InvalidateUserCache(existing.UserID)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "userDetails updated successfully"})
}

func SoftDeleteUserDetailsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var existing models.UserDetails
	_ = db.DB.Select("user_id").First(&existing, id).Error

	if err := db.DB.Delete(&models.UserDetails{}, id).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete userDetail")
		return
	}
	if existing.UserID > 0 {
		utils.InvalidateUserCache(existing.UserID)
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "UserDetail soft-deleted successfully"})
}

/* ######################################## QUIZ EVENT MODEL FUNCTIONS ######################################## */

func CreateQuizEventHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	if user.UserType != "admin" && user.UserType != "teacher" {
		utils.WriteError(w, http.StatusForbidden, "Unauthorized: Only admins & teachers can create QuizEvent")
		return
	}

	var reqBody map[string]any
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	quizJson, ok := reqBody["quiz_json"].(map[string]any)
	if !ok {
		utils.WriteError(w, http.StatusBadRequest, "quiz_json must be a JSON object")
		return
	}
	quizName, ok := reqBody["quiz_event_name"].(string)
	if !ok || strings.TrimSpace(quizName) == "" {
		utils.WriteError(w, http.StatusBadRequest, "quiz_event_name is required")
		return
	}

	newQuizEvent := models.QuizEvent{
		QuizEventName: strings.TrimSpace(quizName),
		UserID:        user.ID,
	}
	if _, err := newQuizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Internal json file writing error: "+err.Error())
		return
	}

	if err := db.DB.Create(&newQuizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create QuizEvent: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusCreated, newQuizEvent)
}

func RetrieveQuizEventListHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	query := db.DB.Preload("EventResults")
	if user.UserType == "admin" {
		if strings.EqualFold(r.URL.Query().Get("include_deleted"), "true") {
			query = query.Unscoped()
		}
	} else {
		query = query.Where("user_id = ?", user.ID)
	}

	var listQuizEvent []models.QuizEvent
	if err := query.Order("id DESC").Find(&listQuizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Could not fetch list of QuizEvents")
		return
	}

	utils.WriteJSON(w, http.StatusOK, listQuizEvent)
}

func RetrieveQuizEventDetailHandler(w http.ResponseWriter, r *http.Request) {
	_, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "QuizEvent not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, quizEvent)
}

func UpdateQuizEventPatchHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.Unscoped().First(&quizEvent, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "QuizEvent not found")
		return
	}

	if user.UserType != "admin" && quizEvent.UserID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, ok := updates["deleted_at"]; ok && user.UserType == "admin" {
		if err := db.DB.Unscoped().Model(&quizEvent).Update("deleted_at", nil).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to restore QuizEvent")
			return
		}
		delete(updates, "deleted_at")
	}

	delete(updates, "id")
	delete(updates, "user_id")

	if len(updates) > 0 {
		if err := db.DB.Model(&models.QuizEvent{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to update QuizEvent")
			return
		}
	}

	utils.InvalidateQuizCache(uint(id), "")
	utils.RecordAudit(user, "quiz_event.update", "quiz_event", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "QuizEvent updated successfully"})
}

func SoftDeleteQuizEventHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "QuizEvent not found")
		return
	}

	if user.UserType != "admin" && quizEvent.UserID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if err := db.DB.Delete(&models.QuizEvent{}, id).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete QuizEvent")
		return
	}

	utils.InvalidateQuizCache(uint(id), "")
	utils.RecordAudit(user, "quiz_event.delete", "quiz_event", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "QuizEvent soft-deleted successfully"})
}

/* ######################################## EVENT RESULT MODEL FUNCTIONS ######################################## */

func CreateEventResultHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	if user.UserType != "admin" && user.UserType != "teacher" {
		utils.WriteError(w, http.StatusForbidden, "Unauthorized: Only admins & teachers can create EventResult")
		return
	}

	var eventResult models.EventResult
	if err := json.NewDecoder(r.Body).Decode(&eventResult); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := db.DB.Create(&eventResult).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create EventResult: "+err.Error())
		return
	}
	utils.InvalidateResultsCache(eventResult.QuizEventID)

	utils.WriteJSON(w, http.StatusCreated, eventResult)
}

func RetrieveEventResultListHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	query := db.DB.Preload("QuizEvent").Preload("User").Preload("User.UserDetails")
	if user.UserType == "admin" {
		if strings.EqualFold(r.URL.Query().Get("include_deleted"), "true") {
			query = query.Unscoped()
		}
	} else {
		query = query.Where("user_id = ?", user.ID)
	}

	var listEventResult []models.EventResult
	if err := query.Order("id DESC").Find(&listEventResult).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Could not fetch list of EventResults")
		return
	}

	utils.WriteJSON(w, http.StatusOK, listEventResult)
}

func RetrieveEventResultDetailHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var eventResult models.EventResult
	if err := db.DB.Preload("QuizEvent").First(&eventResult, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "EventResult not found")
		return
	}

	if user.UserType != "admin" && eventResult.UserID != user.ID && eventResult.QuizEvent.UserID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	utils.WriteJSON(w, http.StatusOK, eventResult)
}

func UpdateEventResultPatchHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdmin(w, r)
	if !ok {
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, ok := updates["deleted_at"]; ok {
		var eventResult models.EventResult
		if err := db.DB.Unscoped().First(&eventResult, id).Error; err != nil {
			utils.WriteError(w, http.StatusNotFound, "EventResult not found")
			return
		}
		if err := db.DB.Unscoped().Model(&eventResult).Update("deleted_at", nil).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to restore EventResult")
			return
		}
		delete(updates, "deleted_at")
	}

	delete(updates, "id")

	if len(updates) > 0 {
		if err := db.DB.Model(&models.EventResult{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to update EventResult")
			return
		}
	}
	var updatedER models.EventResult
	if db.DB.Unscoped().Select("quiz_event_id").First(&updatedER, id).Error == nil {
		utils.InvalidateResultsCache(updatedER.QuizEventID)
	}

	utils.RecordAudit(adminUser, "event_result.update", "event_result", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "EventResult updated successfully"})
}

func SoftDeleteEventResultHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdmin(w, r)
	if !ok {
		return
	}

	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid ID")
		return
	}

	var existing models.EventResult
	_ = db.DB.Select("quiz_event_id").First(&existing, id).Error

	if err := db.DB.Delete(&models.EventResult{}, id).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete EventResult")
		return
	}
	if existing.QuizEventID > 0 {
		utils.InvalidateResultsCache(existing.QuizEventID)
	}

	utils.RecordAudit(adminUser, "event_result.delete", "event_result", uint(id), nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "EventResult soft-deleted successfully"})
}
