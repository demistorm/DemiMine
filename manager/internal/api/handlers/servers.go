package handlers

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/demimine/manager/internal/config"
	"github.com/demimine/manager/internal/docker"
	"github.com/demimine/manager/internal/mc"
	"github.com/demimine/manager/internal/minimotd"
	"github.com/demimine/manager/internal/models"
	"github.com/demimine/manager/internal/spark"
	"github.com/demimine/manager/internal/util"
	"github.com/go-chi/chi/v5"
)

type ServerHandler struct {
	db             *sql.DB
	docker         *docker.Client
	consoleManager *docker.ConsoleManager
	cfg            *config.Config
	minimotdMgr    *minimotd.Manager
	sparkInstaller *spark.Installer
	fileLinks      *FileLinkHandler
}

func NewServerHandler(db *sql.DB, dockerClient *docker.Client, consoleManager *docker.ConsoleManager, cfg *config.Config, minimotdMgr *minimotd.Manager, sparkInstaller *spark.Installer) *ServerHandler {
	if dockerClient == nil {
		panic("dockerClient is nil in NewServerHandler")
	}
	return &ServerHandler{
		db:             db,
		docker:         dockerClient,
		consoleManager: consoleManager,
		cfg:            cfg,
		minimotdMgr:    minimotdMgr,
		sparkInstaller: sparkInstaller,
	}
}

func (h *ServerHandler) SetFileLinkHandler(fl *FileLinkHandler) {
	h.fileLinks = fl
}

func nullStringToPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	return &ns.String
}

func getUDPPort(ns sql.NullInt64) int {
	if ns.Valid {
		return int(ns.Int64)
	}
	return 0
}

func (h *ServerHandler) List(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.Query(`
		SELECT s.id, s.name, s.sanitized_name, s.type, s.version, s.proxy_id, p.name, s.ram_mb, s.domain,
		       s.backup_interval_days, s.scheduled_start, s.scheduled_stop,
		       s.host_port, s.udp_port, s.status, s.canvas_x, s.canvas_y, s.jar_build, s.created_at,
		       COALESCE(pc.cnt, 0) as player_count, s.minimotd_line1, s.minimotd_line2, s.start_on_boot,
		       s.jvm_flags, s.java_override
		FROM servers s
		LEFT JOIN proxies p ON s.proxy_id = p.id
		LEFT JOIN (SELECT server_id, COUNT(*) as cnt FROM players GROUP BY server_id) pc ON pc.server_id = s.id
		ORDER BY s.created_at DESC
	`)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to list servers"})
		return
	}
	defer rows.Close()

	servers := []models.ServerResponse{}
	for rows.Next() {
		var s models.ServerResponse
		var sanitizedName string
		var proxyID sql.NullInt64
		var proxySanitizedName sql.NullString
		var domain sql.NullString
		var scheduledStart sql.NullString
		var scheduledStop sql.NullString
		var hostPort sql.NullInt64
		var udpPort sql.NullInt64
		var minimotdLine1 sql.NullString
		var minimotdLine2 sql.NullString
		var jvmFlags sql.NullString
		var javaOverride sql.NullString

		err := rows.Scan(
			&s.ID, &s.Name, &sanitizedName, &s.Type, &s.Version, &proxyID, &proxySanitizedName, &s.RAMMB, &domain,
			&s.BackupIntervalDays, &scheduledStart, &scheduledStop,
			&hostPort, &udpPort, &s.Status, &s.CanvasX, &s.CanvasY, &s.JarBuild, &s.CreatedAt, &s.PlayerCount,
			&minimotdLine1, &minimotdLine2, &s.StartOnBoot,
			&jvmFlags, &javaOverride,
		)
		if err != nil {
			continue
		}

		if proxyID.Valid {
			pid := int64(proxyID.Int64)
			s.ProxyID = &pid
		}
		s.ProxyName = nullStringToPtr(proxySanitizedName)
		s.Domain = nullStringToPtr(domain)
		s.ScheduledStart = nullStringToPtr(scheduledStart)
		s.ScheduledStop = nullStringToPtr(scheduledStop)
		if hostPort.Valid {
			hp := int(hostPort.Int64)
			s.HostPort = &hp
		}
		if udpPort.Valid {
			up := int(udpPort.Int64)
			s.UDPPort = &up
		}
		s.IconPath = h.getIconPath(s.ID, sanitizedName)
		s.MinimotdLine1 = nullStringToPtr(minimotdLine1)
		s.MinimotdLine2 = nullStringToPtr(minimotdLine2)
		s.JVMFlags = nullStringToPtr(jvmFlags)
		s.JavaOverride = nullStringToPtr(javaOverride)

		servers = append(servers, s)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(servers)
}

type CreateServerRequest struct {
	Name                string  `json:"name"`
	Type                string  `json:"type"`
	Version             string  `json:"version"`
	ProxyID             *int64  `json:"proxy_id"`
	HostPort            *int    `json:"host_port"`
	RAMMB               int     `json:"ram_mb"`
	Domain              *string `json:"domain"`
	BackupIntervalDays  int     `json:"backup_interval_days"`
	ScheduledStart      *string `json:"scheduled_start"`
	ScheduledStop       *string `json:"scheduled_stop"`
	MinimotdLine1       *string `json:"minimotd_line1"`
	MinimotdLine2       *string `json:"minimotd_line2"`
	StartOnBoot         int     `json:"start_on_boot"`
}

func (h *ServerHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req CreateServerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	if req.Name == "" || req.Type == "" || req.Version == "" || req.RAMMB == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "name, type, version, and ram_mb are required"})
		return
	}

	if req.ProxyID == nil && req.HostPort == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "either proxy_id or host_port must be specified"})
		return
	}

	force := r.URL.Query().Get("force") == "true"

	if req.HostPort != nil && !force {
		var existingName string
		err := h.db.QueryRow("SELECT name FROM servers WHERE host_port = ?", *req.HostPort).Scan(&existingName)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   "port_in_use",
				"port":    *req.HostPort,
				"used_by": existingName,
			})
			return
		}

		var proxySanitizedName string
		err = h.db.QueryRow("SELECT name FROM proxies WHERE host_port = ?", *req.HostPort).Scan(&proxySanitizedName)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   "port_in_use",
				"port":    *req.HostPort,
				"used_by": proxySanitizedName,
			})
			return
		}
	}

	var existingID int
	sanitizedName := util.SanitizeName(req.Name)
	err := h.db.QueryRow("SELECT id FROM servers WHERE sanitized_name = ?", sanitizedName).Scan(&existingID)
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": "server name already exists"})
		return
	}

	var existingProxyID int
	err = h.db.QueryRow("SELECT id FROM proxies WHERE sanitized_name = ?", sanitizedName).Scan(&existingProxyID)
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": "a proxy with this name already exists"})
		return
	}

	if req.ProxyID != nil {
		var proxyExists bool
		err = h.db.QueryRow("SELECT 1 FROM proxies WHERE id = ?", *req.ProxyID).Scan(&proxyExists)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "proxy not found"})
			return
		}
	}

	validTypes := map[string]bool{
		"paper": true, "purpur": true, "fabric": true, "neoforge": true, "forge": true,
		"nanolimbo": true,
	}
	if !validTypes[strings.ToLower(req.Type)] {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error": "invalid server type (must be paper, purpur, fabric, neoforge, forge, or nanolimbo)",
		})
		return
	}

	var hostPortValue *int
	if req.ProxyID != nil {
		basePort := 30000 + int(*req.ProxyID*100)
		var maxPort sql.NullInt64
		err = h.db.QueryRow("SELECT COALESCE(MAX(host_port), ?) FROM servers WHERE proxy_id = ?", basePort, *req.ProxyID).Scan(&maxPort)
		if err != nil {
			maxPort.Int64 = int64(basePort)
		}
		autoPort := int(maxPort.Int64) + 1
		hostPortValue = &autoPort
	} else if req.HostPort != nil {
		hostPortValue = req.HostPort
	}

	var minimotdLine1, minimotdLine2 interface{}
	if req.MinimotdLine1 != nil {
		minimotdLine1 = *req.MinimotdLine1
	} else {
		minimotdLine1 = nil
	}
	if req.MinimotdLine2 != nil {
		minimotdLine2 = *req.MinimotdLine2
	} else {
		minimotdLine2 = nil
	}

	result, err := h.db.Exec(`
		INSERT INTO servers (name, sanitized_name, type, version, proxy_id, host_port, ram_mb, domain, backup_interval_days, scheduled_start, scheduled_stop, status, canvas_x, canvas_y, minimotd_line1, minimotd_line2, start_on_boot)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'stopped', 4000, 4000, ?, ?, ?)
	`, req.Name, sanitizedName, req.Type, req.Version, req.ProxyID, hostPortValue, req.RAMMB, req.Domain, req.BackupIntervalDays, req.ScheduledStart, req.ScheduledStop, minimotdLine1, minimotdLine2, req.StartOnBoot)

	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to create server"})
		return
	}

	id, _ := result.LastInsertId()

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	if err := os.MkdirAll(serverPath, 0755); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to create server directory"})
		return
	}

	jarPath := filepath.Join(serverPath, "server.jar")
	jarBuild, jarHash, err := mc.DownloadServerJar(req.Type, req.Version, jarPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to download server jar: %v", err)})
		return
	}

	if req.Type == "paper" {
		if _, err := h.db.Exec("UPDATE servers SET jar_build = ? WHERE id = ?", jarBuild, id); err != nil {
			fmt.Printf("Failed to update jar_build for server %d: %v\n", id, err)
		}
	} else if req.Type == "purpur" {
		if _, err := h.db.Exec("UPDATE servers SET jar_hash = ? WHERE id = ?", jarHash, id); err != nil {
			fmt.Printf("Failed to update jar_hash for server %d: %v\n", id, err)
		}
	}

	defaultFlags := mc.GetDefaultJVMFlags(req.Type, req.Version)
	if _, err := h.db.Exec("UPDATE servers SET jvm_flags = ? WHERE id = ?", defaultFlags, id); err != nil {
		fmt.Printf("Failed to set default JVM flags for server %d: %v\n", id, err)
	}

	if err := mc.WriteEntrypointScript(serverPath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to write entrypoint script: %v", err)})
		return
	}
	props := mc.DefaultServerProperties()
	if hostPortValue != nil {
		props.Set("server-port", strconv.Itoa(*hostPortValue))
	}
	if req.ProxyID != nil {
		props.Set("online-mode", "false")
	}
	props.WriteToFile(filepath.Join(serverPath, "server.properties"))

	if err := os.WriteFile(filepath.Join(serverPath, "eula.txt"), []byte("eula=true\n"), 0644); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to create eula.txt"})
		return
	}

	if h.sparkInstaller != nil {
		if err := h.sparkInstaller.InstallSparkForServer(req.Type, req.Version, req.Name, id); err != nil {
			log.Printf("Failed to install Spark for server %s: %v", req.Name, err)
		}
	}

	if strings.ToLower(req.Type) == "fabric" {
		if err := mc.InstallFabricAPI(serverPath, req.Version); err != nil {
			log.Printf("Failed to install Fabric API for server %s: %v", req.Name, err)
		}
	}

	if req.ProxyID != nil {
		var forwardingSecret string
		var proxySanitizedName string
		var proxyHostPort int
		err := h.db.QueryRow("SELECT forwarding_secret, sanitized_name, host_port FROM proxies WHERE id = ?", *req.ProxyID).Scan(&forwardingSecret, &proxySanitizedName, &proxyHostPort)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": "failed to get forwarding secret"})
			return
		}

		// Generate NanoLimbo config if server type is nanolimbo
		if strings.ToLower(req.Type) == "nanolimbo" {
			if hostPortValue != nil {
				if err := mc.WriteNanoLimboConfig(serverPath, forwardingSecret, *hostPortValue); err != nil {
					fmt.Printf("Failed to write NanoLimbo config: %v\n", err)
				}
			}
		}

		if err := ConfigureServerProxy(serverPath, req.Type, req.Version, forwardingSecret); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to configure proxy: %v", err)})
			return
		}
		if err := SyncProxyConfig(h.db, *req.ProxyID, h.cfg.ServersDir); err != nil {
		}

		if strings.ToLower(req.Type) == "nanolimbo" && isAuthServer(req.Name, req.Type) {
			proxyPath := filepath.Join(h.cfg.ServersDir, proxySanitizedName)
			if err := updateDemiAuthLoginServer(proxyPath, sanitizedName); err != nil {
				fmt.Printf("Warning: failed to update DemiAuth config: %v\n", err)
			}
		}

		if req.MinimotdLine1 != nil && *req.MinimotdLine1 != "" || req.MinimotdLine2 != nil && *req.MinimotdLine2 != "" {
			line1 := ""
			line2 := ""
			if req.MinimotdLine1 != nil {
				line1 = *req.MinimotdLine1
			}
			if req.MinimotdLine2 != nil {
				line2 = *req.MinimotdLine2
			}

			iconPath := filepath.Join(serverPath, "server-icon.png")
			hasIcon := false
			if _, err := os.Stat(iconPath); err == nil {
				hasIcon = true
			}

			if err := h.minimotdMgr.CreateExtraConfig(proxySanitizedName, sanitizedName, line1, line2, hasIcon); err != nil {
				fmt.Printf("Failed to create MiniMOTD extra config: %v\n", err)
			}

			if hasIcon {
				iconData, err := os.ReadFile(iconPath)
				if err == nil {
					if err := h.minimotdMgr.CopyIcon(proxySanitizedName, sanitizedName, iconData); err != nil {
						fmt.Printf("Failed to copy icon to MiniMOTD: %v\n", err)
					}
				}
			}
		}

		if req.Domain != nil && *req.Domain != "" {
			if err := h.minimotdMgr.AddVirtualHost(proxySanitizedName, *req.Domain, fmt.Sprintf("%d", proxyHostPort), sanitizedName); err != nil {
				fmt.Printf("Failed to add virtual host to MiniMOTD: %v\n", err)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]int64{"id": id})
}

func (h *ServerHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var s models.ServerResponse
	var proxyID sql.NullInt64
	var proxySanitizedName sql.NullString
	var domain sql.NullString
	var scheduledStart sql.NullString
	var scheduledStop sql.NullString
	var hostPort sql.NullInt64
	var udpPort sql.NullInt64
	var minimotdLine1 sql.NullString
	var minimotdLine2 sql.NullString
	var jvmFlags sql.NullString
	var javaOverride sql.NullString

	var getSanitizedName string
	err = h.db.QueryRow(`
		SELECT s.id, s.name, s.sanitized_name, s.type, s.version, s.proxy_id, p.name, s.ram_mb, s.domain,
		       s.backup_interval_days, s.scheduled_start, s.scheduled_stop,
		       s.start_on_boot,
		       s.host_port, s.udp_port, s.status, s.canvas_x, s.canvas_y, s.jar_build, s.created_at,
		       COALESCE((SELECT COUNT(*) FROM players WHERE server_id = s.id), 0) as player_count,
		       s.minimotd_line1, s.minimotd_line2, s.jvm_flags, s.java_override
		FROM servers s
		LEFT JOIN proxies p ON s.proxy_id = p.id
		WHERE s.id = ?
	`, id).Scan(
		&s.ID, &s.Name, &getSanitizedName, &s.Type, &s.Version, &proxyID, &proxySanitizedName, &s.RAMMB, &domain,
		&s.BackupIntervalDays, &scheduledStart, &scheduledStop,
		&s.StartOnBoot,
		&hostPort, &udpPort, &s.Status, &s.CanvasX, &s.CanvasY, &s.JarBuild, &s.CreatedAt, &s.PlayerCount,
		&minimotdLine1, &minimotdLine2, &jvmFlags, &javaOverride,
	)

	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to get server"})
		return
	}

	if proxyID.Valid {
		pid := proxyID.Int64
		s.ProxyID = &pid
	}
	s.ProxyName = nullStringToPtr(proxySanitizedName)
	s.Domain = nullStringToPtr(domain)
	s.ScheduledStart = nullStringToPtr(scheduledStart)
	s.ScheduledStop = nullStringToPtr(scheduledStop)
	if hostPort.Valid {
		hp := int(hostPort.Int64)
		s.HostPort = &hp
	}
	if udpPort.Valid {
		up := int(udpPort.Int64)
		s.UDPPort = &up
	}
	s.IconPath = h.getIconPath(s.ID, getSanitizedName)
	s.JVMFlags = nullStringToPtr(jvmFlags)
	s.JavaOverride = nullStringToPtr(javaOverride)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s)
}

func (h *ServerHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	var status string
	var proxyID sql.NullInt64
	var domain sql.NullString
	err = h.db.QueryRow("SELECT name, sanitized_name, status, proxy_id, domain FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName, &status, &proxyID, &domain)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	ctx := context.Background()
	if status == "running" {
		timeout := 10
		_ = h.docker.StopContainer(ctx, sanitizedName, &timeout)
	}

	if exists, _ := h.docker.ContainerExists(ctx, sanitizedName); exists {
		_ = h.docker.RemoveContainer(ctx, sanitizedName)
	}

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	_ = os.RemoveAll(serverPath)

	// detach anything that linked from/to this server so nothing dangles
	if h.fileLinks != nil {
		h.fileLinks.CleanupEntityDeleted("server", id)
	}

	result, err := h.db.Exec("DELETE FROM servers WHERE id = ?", id)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to delete server"})
		return
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	if proxyID.Valid {
		_ = SyncProxyConfig(h.db, proxyID.Int64, h.cfg.ServersDir)

		var proxySanitizedName string
		var proxyHostPort int
		if err := h.db.QueryRow("SELECT sanitized_name, host_port FROM proxies WHERE id = ?", proxyID.Int64).Scan(&proxySanitizedName, &proxyHostPort); err == nil {
			_ = h.minimotdMgr.DeleteExtraConfig(proxySanitizedName, sanitizedName)
			_ = h.minimotdMgr.DeleteIcon(proxySanitizedName, sanitizedName)
			if domain.Valid {
				_ = h.minimotdMgr.RemoveVirtualHost(proxySanitizedName, domain.String, fmt.Sprintf("%d", proxyHostPort))
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

type UpdateServerRequest struct {
	Name                *string `json:"name"`
	RAMMB               *int    `json:"ram_mb"`
	BackupIntervalDays  *int    `json:"backup_interval_days"`
	ScheduledStart      *string `json:"scheduled_start"`
	ScheduledStop       *string `json:"scheduled_stop"`
	CanvasX             *int    `json:"canvas_x"`
	CanvasY             *int    `json:"canvas_y"`
	ProxyID             *int64  `json:"proxy_id"`
	Domain              *string `json:"domain"`
	MinimotdLine1       *string `json:"minimotd_line1"`
	MinimotdLine2       *string `json:"minimotd_line2"`
	JVMFlags            *string `json:"jvm_flags"`
	JavaOverride        *string `json:"java_override"`
	StartOnBoot         *int    `json:"start_on_boot"`
	UDPPort             *int    `json:"udp_port"`
}

func (h *ServerHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var req UpdateServerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	var exists bool
	err = h.db.QueryRow("SELECT 1 FROM servers WHERE id = ?", id).Scan(&exists)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	var currentName sql.NullString
	var currentSanitizedName sql.NullString
	var currentProxyID sql.NullInt64
	var currentDomain sql.NullString
	var currentType sql.NullString
	var currentRAMMB sql.NullInt64
	var status string
	var proxyHostPort int
	var proxySanitizedName string

	h.db.QueryRow("SELECT name, sanitized_name, proxy_id, domain, status, type, ram_mb FROM servers WHERE id = ?", id).Scan(&currentName, &currentSanitizedName, &currentProxyID, &currentDomain, &status, &currentType, &currentRAMMB)

	if currentProxyID.Valid {
		h.db.QueryRow("SELECT sanitized_name, host_port FROM proxies WHERE id = ?", currentProxyID.Int64).Scan(&proxySanitizedName, &proxyHostPort)
	}

	if req.Name != nil && currentName.String != *req.Name {
		if status == "running" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "cannot rename server while it is running. Stop the server first."})
			return
		}

		newSanitizedName := util.SanitizeName(*req.Name)

		var existingID int
		err := h.db.QueryRow("SELECT id FROM servers WHERE sanitized_name = ? AND id != ?", newSanitizedName, id).Scan(&existingID)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "a server with a similar name already exists"})
			return
		}

		var existingProxyID int
		err = h.db.QueryRow("SELECT id FROM proxies WHERE sanitized_name = ?", newSanitizedName).Scan(&existingProxyID)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "a proxy with a similar name already exists"})
			return
		}

		oldPath := filepath.Join(h.cfg.ServersDir, currentSanitizedName.String)
		newPath := filepath.Join(h.cfg.ServersDir, newSanitizedName)

		if _, err := os.Stat(oldPath); err == nil {
			if _, err := os.Stat(newPath); err == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "a server directory with this name already exists"})
				return
			}
			if err := os.Rename(oldPath, newPath); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to rename server directory: %v", err)})
				return
			}
		}
	}

	if req.Name != nil {
		h.db.Exec("UPDATE servers SET name = ?, sanitized_name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.Name, util.SanitizeName(*req.Name), id)
	}
	if req.RAMMB != nil {
		h.db.Exec("UPDATE servers SET ram_mb = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.RAMMB, id)
	}
	if req.BackupIntervalDays != nil {
		h.db.Exec("UPDATE servers SET backup_interval_days = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.BackupIntervalDays, id)
	}
	if req.ScheduledStart != nil {
		h.db.Exec("UPDATE servers SET scheduled_start = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.ScheduledStart, id)
	}
	if req.ScheduledStop != nil {
		h.db.Exec("UPDATE servers SET scheduled_stop = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.ScheduledStop, id)
	}
	if req.CanvasX != nil {
		h.db.Exec("UPDATE servers SET canvas_x = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.CanvasX, id)
	}
	if req.CanvasY != nil {
		h.db.Exec("UPDATE servers SET canvas_y = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.CanvasY, id)
	}
	if req.MinimotdLine1 != nil {
		h.db.Exec("UPDATE servers SET minimotd_line1 = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.MinimotdLine1, id)
	}
	if req.MinimotdLine2 != nil {
		h.db.Exec("UPDATE servers SET minimotd_line2 = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.MinimotdLine2, id)
	}
	if req.StartOnBoot != nil {
		h.db.Exec("UPDATE servers SET start_on_boot = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.StartOnBoot, id)
	}
	if req.JVMFlags != nil {
		h.db.Exec("UPDATE servers SET jvm_flags = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.JVMFlags, id)
	}
	if req.JavaOverride != nil {
		h.db.Exec("UPDATE servers SET java_override = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.JavaOverride, id)
	}
	if req.UDPPort != nil {
		if *req.UDPPort > 0 {
			var conflictingName string
			err := h.db.QueryRow("SELECT name FROM servers WHERE udp_port = ? AND id != ?", *req.UDPPort, id).Scan(&conflictingName)
			if err == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error":   "udp_port_in_use",
					"port":    *req.UDPPort,
					"used_by": conflictingName,
				})
				return
			}
			err = h.db.QueryRow("SELECT name FROM proxies WHERE udp_port = ?", *req.UDPPort).Scan(&conflictingName)
			if err == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error":   "udp_port_in_use",
					"port":    *req.UDPPort,
					"used_by": conflictingName,
				})
				return
			}
			err = h.db.QueryRow("SELECT name FROM servers WHERE host_port = ?", *req.UDPPort).Scan(&conflictingName)
			if err == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error":   "udp_port_in_use",
					"port":    *req.UDPPort,
					"used_by": conflictingName,
				})
				return
			}
			err = h.db.QueryRow("SELECT name FROM proxies WHERE host_port = ?", *req.UDPPort).Scan(&conflictingName)
			if err == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error":   "udp_port_in_use",
					"port":    *req.UDPPort,
					"used_by": conflictingName,
				})
				return
			}
			h.db.Exec("UPDATE servers SET udp_port = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.UDPPort, id)
		} else {
			h.db.Exec("UPDATE servers SET udp_port = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)
		}
	}

	// write user_jvm_args.txt for Forge/NeoForge when RAM or JVM flags change
	if currentType.Valid && (currentType.String == "forge" || currentType.String == "neoforge") && currentSanitizedName.Valid {
		needsWrite := req.RAMMB != nil || req.JVMFlags != nil
		if needsWrite {
			ramMB := int(currentRAMMB.Int64)
			if req.RAMMB != nil {
				ramMB = *req.RAMMB
			}
			jvmFlags := ""
			if req.JVMFlags != nil {
				jvmFlags = *req.JVMFlags
			} else {
				var flags sql.NullString
				h.db.QueryRow("SELECT jvm_flags FROM servers WHERE id = ?", id).Scan(&flags)
				if flags.Valid {
					jvmFlags = flags.String
				}
			}
			serverPath := filepath.Join(h.cfg.ServersDir, currentSanitizedName.String)
			if err := mc.WriteUserJVMArgs(serverPath, ramMB, jvmFlags); err != nil {
				fmt.Printf("Failed to write user_jvm_args.txt for server %d: %v\n", id, err)
			}
		}
	}

	var hasConfig bool
	var minimotdLine1, minimotdLine2 sql.NullString
	h.db.QueryRow("SELECT minimotd_line1, minimotd_line2 FROM servers WHERE id = ?", id).Scan(&minimotdLine1, &minimotdLine2)
	hasConfig = minimotdLine1.Valid || minimotdLine2.Valid

	if req.ProxyID != nil {
		if *req.ProxyID == 0 {
			if currentProxyID.Valid && hasConfig {
				_ = h.minimotdMgr.DeleteExtraConfig(proxySanitizedName, currentSanitizedName.String)
				if currentDomain.Valid {
					_ = h.minimotdMgr.RemoveVirtualHost(proxySanitizedName, currentDomain.String, fmt.Sprintf("%d", proxyHostPort))
				}
			}
			_ = RemoveServerFromProxy(h.db, id, h.cfg.ServersDir)
		} else {
			var newProxySanitizedName string
			var newProxyHostPort int
			err := h.db.QueryRow("SELECT sanitized_name, host_port FROM proxies WHERE id = ?", *req.ProxyID).Scan(&newProxySanitizedName, &newProxyHostPort)
			if err == nil {
				if hasConfig {
					_ = h.minimotdMgr.DeleteExtraConfig(proxySanitizedName, currentSanitizedName.String)
					_ = h.minimotdMgr.DeleteIcon(proxySanitizedName, currentSanitizedName.String)
					if currentDomain.Valid {
						_ = h.minimotdMgr.RemoveVirtualHost(proxySanitizedName, currentDomain.String, fmt.Sprintf("%d", proxyHostPort))
					}

					line1 := ""
					line2 := ""
					if minimotdLine1.Valid {
						line1 = minimotdLine1.String
					}
					if minimotdLine2.Valid {
						line2 = minimotdLine2.String
					}

					serverPath := filepath.Join(h.cfg.ServersDir, currentSanitizedName.String)
					iconPath := filepath.Join(serverPath, "server-icon.png")
					hasIcon := false
					if _, err := os.Stat(iconPath); err == nil {
						hasIcon = true
					}

					if err := h.minimotdMgr.CreateExtraConfig(newProxySanitizedName, currentSanitizedName.String, line1, line2, hasIcon); err != nil {
						fmt.Printf("Failed to create MiniMOTD extra config: %v\n", err)
					}

					if hasIcon {
						iconData, err := os.ReadFile(iconPath)
						if err == nil {
							if err := h.minimotdMgr.CopyIcon(newProxySanitizedName, currentSanitizedName.String, iconData); err != nil {
								fmt.Printf("Failed to copy icon to MiniMOTD: %v\n", err)
							}
						}
					}

					if currentDomain.Valid {
						if err := h.minimotdMgr.AddVirtualHost(newProxySanitizedName, currentDomain.String, fmt.Sprintf("%d", newProxyHostPort), currentSanitizedName.String); err != nil {
							fmt.Printf("Failed to add virtual host to MiniMOTD: %v\n", err)
						}
					}
				}
			}
			_, _ = AssignServerToProxy(h.db, id, *req.ProxyID, h.cfg.ServersDir)
		}
	}
	if req.Domain != nil {
		h.db.Exec("UPDATE servers SET domain = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", *req.Domain, id)
		var proxyID sql.NullInt64
		h.db.QueryRow("SELECT proxy_id FROM servers WHERE id = ?", id).Scan(&proxyID)
		if proxyID.Valid {
			_ = SyncProxyConfig(h.db, proxyID.Int64, h.cfg.ServersDir)

			if currentDomain.Valid {
				_ = h.minimotdMgr.RemoveVirtualHost(proxySanitizedName, currentDomain.String, fmt.Sprintf("%d", proxyHostPort))
			}

			if *req.Domain != "" && hasConfig {
				if err := h.minimotdMgr.AddVirtualHost(proxySanitizedName, *req.Domain, fmt.Sprintf("%d", proxyHostPort), currentSanitizedName.String); err != nil {
					fmt.Printf("Failed to add virtual host to MiniMOTD: %v\n", err)
				}
			}
		}
	}

	if req.Name != nil && hasConfig && currentProxyID.Valid {
		domain := ""
		if currentDomain.Valid {
			domain = currentDomain.String
		}

		newSanitizedName := util.SanitizeName(*req.Name)

		line1 := ""
		line2 := ""
		if minimotdLine1.Valid {
			line1 = minimotdLine1.String
		}
		if minimotdLine2.Valid {
			line2 = minimotdLine2.String
		}

		serverPath := filepath.Join(h.cfg.ServersDir, currentSanitizedName.String)
		hasIcon := false
		if _, err := os.Stat(filepath.Join(serverPath, "server-icon.png")); err == nil {
			hasIcon = true
		}

		if err := h.minimotdMgr.RenameServer(proxySanitizedName, currentSanitizedName.String, newSanitizedName, domain, fmt.Sprintf("%d", proxyHostPort), line1, line2, hasIcon); err != nil {
			fmt.Printf("Failed to rename MiniMOTD config: %v\n", err)
		}
	}

	if req.Name != nil && currentProxyID.Valid {
		if err := SyncProxyConfig(h.db, currentProxyID.Int64, h.cfg.ServersDir); err != nil {
			fmt.Printf("Warning: failed to sync proxy config after rename: %v\n", err)
		}
	}

	if (req.MinimotdLine1 != nil || req.MinimotdLine2 != nil) && currentProxyID.Valid {
		line1 := ""
		line2 := ""
		if req.MinimotdLine1 != nil {
			line1 = *req.MinimotdLine1
		} else if minimotdLine1.Valid {
			line1 = minimotdLine1.String
		}
		if req.MinimotdLine2 != nil {
			line2 = *req.MinimotdLine2
		} else if minimotdLine2.Valid {
			line2 = minimotdLine2.String
		}

		serverPath := filepath.Join(h.cfg.ServersDir, currentSanitizedName.String)
		iconPath := filepath.Join(serverPath, "server-icon.png")
		hasIcon := false
		if _, err := os.Stat(iconPath); err == nil {
			hasIcon = true
		}

		if line1 != "" || line2 != "" {
			if err := h.minimotdMgr.UpdateExtraConfig(proxySanitizedName, currentSanitizedName.String, line1, line2, hasIcon); err != nil {
				fmt.Printf("Failed to update MiniMOTD extra config: %v\n", err)
			}
		} else {
			_ = h.minimotdMgr.DeleteExtraConfig(proxySanitizedName, currentSanitizedName.String)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) Start(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName, serverType, version string
	var ramMB int
	var hostPort sql.NullInt64
	var udpPort sql.NullInt64
	var jvmFlags sql.NullString
	var javaOverride sql.NullString
	err = h.db.QueryRow(`
		SELECT name, sanitized_name, type, version, ram_mb, host_port, udp_port, jvm_flags, java_override FROM servers WHERE id = ?`, id).
		Scan(&name, &sanitizedName, &serverType, &version, &ramMB, &hostPort, &udpPort, &jvmFlags, &javaOverride)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	port := 0
	if hostPort.Valid {
		port = int(hostPort.Int64)
	}

	jvmFlagsStr := ""
	if jvmFlags.Valid {
		jvmFlagsStr = jvmFlags.String
	}

	javaOverrideStr := ""
	if javaOverride.Valid {
		javaOverrideStr = javaOverride.String
	}

	cfg := &docker.ServerContainerConfig{
		Name:         sanitizedName,
		ServerType:   serverType,
		Version:      version,
		RAMMB:        ramMB,
		JVMFlags:     jvmFlagsStr,
		JavaOverride: javaOverrideStr,
		ServerPath:   filepath.Join(h.cfg.HostServersDir, sanitizedName),
		NetworkName:  h.cfg.NetworkName,
		HostPort:     port,
		UDPPort:      getUDPPort(udpPort),
		ExtraMounts:  LinksToMounts(h.db, h.cfg.ServersDir, h.cfg.HostServersDir, "server", id),
	}

	ctx := context.Background()
	if err := h.docker.StartContainer(ctx, sanitizedName, cfg); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to start server: %v", err)})
		return
	}

	h.db.Exec("UPDATE servers SET status = 'running', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": fmt.Sprintf("Server %s started", name),
	})
}

func (h *ServerHandler) Stop(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	ctx := context.Background()
	timeout := 30
	if err := h.docker.StopContainer(ctx, sanitizedName, &timeout); err != nil {
		if strings.Contains(err.Error(), "No such container") {
			h.db.Exec("UPDATE servers SET status = 'stopped', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]bool{"success": true})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to stop server: %v", err)})
		return
	}

	h.db.Exec("UPDATE servers SET status = 'stopped', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) Restart(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName, serverType, version string
	var ramMB int
	var hostPort sql.NullInt64
	var udpPort sql.NullInt64
	var jvmFlags sql.NullString
	var javaOverride sql.NullString
	err = h.db.QueryRow(`
		SELECT name, sanitized_name, type, version, ram_mb, host_port, udp_port, jvm_flags, java_override FROM servers WHERE id = ?`, id).
		Scan(&name, &sanitizedName, &serverType, &version, &ramMB, &hostPort, &udpPort, &jvmFlags, &javaOverride)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	ctx := context.Background()
	timeout := 30

	if err := h.docker.StopContainer(ctx, sanitizedName, &timeout); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to stop server: %v", err)})
		return
	}

	h.db.Exec("UPDATE servers SET status = 'stopped', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)

	containerID, err := h.docker.GetContainerID(ctx, sanitizedName)
	if err == nil && containerID != "" {
		if err := h.docker.WaitForContainer(ctx, containerID, 45*time.Second); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to wait for container to stop: %v", err)})
			return
		}
	}

	port := 0
	if hostPort.Valid {
		port = int(hostPort.Int64)
	}

	jvmFlagsStr := ""
	if jvmFlags.Valid {
		jvmFlagsStr = jvmFlags.String
	}

	javaOverrideStr := ""
	if javaOverride.Valid {
		javaOverrideStr = javaOverride.String
	}

	cfg := &docker.ServerContainerConfig{
		Name:         sanitizedName,
		ServerType:   serverType,
		Version:      version,
		RAMMB:        ramMB,
		JVMFlags:     jvmFlagsStr,
		JavaOverride: javaOverrideStr,
		ServerPath:   filepath.Join(h.cfg.HostServersDir, sanitizedName),
		NetworkName:  h.cfg.NetworkName,
		HostPort:     port,
		UDPPort:      getUDPPort(udpPort),
		ExtraMounts:  LinksToMounts(h.db, h.cfg.ServersDir, h.cfg.HostServersDir, "server", id),
	}

	// AutoRemove is async, so the old container may still exist here with stale
	// port config — force it away so StartContainer recreates with fresh config
	_ = h.docker.RemoveContainer(ctx, "demimine-"+sanitizedName)

	if err := h.docker.StartContainer(ctx, sanitizedName, cfg); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("failed to restart server: %v", err)})
		return
	}

	h.db.Exec("UPDATE servers SET status = 'running', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) GetLogs(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	lines := 100
	if l := r.URL.Query().Get("lines"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			lines = parsed
		}
	}

	ctx := context.Background()
	logs, err := h.docker.GetContainerLogs(ctx, sanitizedName, lines)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to get logs"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string][]string{"logs": logs})
}

type CommandRequest struct {
	Command string `json:"command"`
}

func (h *ServerHandler) ExecuteCommand(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name string
	err = h.db.QueryRow("SELECT name FROM servers WHERE id = ?", id).Scan(&name)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	var req CommandRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	if req.Command == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "command required"})
		return
	}

	if err := h.consoleManager.SendCommand(id, req.Command); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to execute command"})
		return
	}

	h.db.Exec("INSERT INTO command_history (server_id, command) VALUES (?, ?)", id, req.Command)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) GetCommandHistory(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	rows, err := h.db.Query(
		"SELECT command, executed_at FROM command_history WHERE server_id = ? ORDER BY executed_at DESC LIMIT ?",
		id, limit,
	)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to get history"})
		return
	}
	defer rows.Close()

	var commands []map[string]string
	for rows.Next() {
		var cmd, executedAt string
		if err := rows.Scan(&cmd, &executedAt); err != nil {
			continue
		}
		commands = append(commands, map[string]string{
			"command":     cmd,
			"executed_at": executedAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"commands": commands})
}

func (h *ServerHandler) ListFiles(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		relativePath = "/"
	}

	relativePath = filepath.Clean("/" + relativePath)
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	fullPath := filepath.Join(serverPath, relativePath)

	if !strings.HasPrefix(fullPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	entries, err := os.ReadDir(fullPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "directory not found"})
		return
	}

	files := make([]map[string]interface{}, len(entries))
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i, entry := range entries {
		wg.Add(1)
		go func(idx int, e fs.DirEntry) {
			defer wg.Done()

			name := e.Name()
			isDir := e.IsDir()
			var size int64
			var modified string

			// Stat (not DirEntry.Info) so linked items report the real file/folder
			if info, err := os.Stat(filepath.Join(fullPath, name)); err == nil {
				latest := info.ModTime()
				if !info.IsDir() {
					size = info.Size()
				} else if t := latestModTime(filepath.Join(fullPath, name), 1); t.After(latest) {
					// a folder's own mtime only bumps on direct add/remove, so dig
					// for the newest change anywhere under it
					latest = t
				}
				// real offset, not a fake "Z" — the frontend converts from this
				modified = latest.Format(time.RFC3339)
			}

			mu.Lock()
			files[idx] = map[string]interface{}{
				"name":     name,
				"is_dir":   isDir,
				"size":     size,
				"modified": modified,
			}
			mu.Unlock()
		}(i, entry)
	}
	wg.Wait()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"path":    relativePath,
		"entries": files,
	})
}

func (h *ServerHandler) GetFileContent(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "path required"})
		return
	}

	relativePath = filepath.Clean("/" + relativePath)
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	fullPath := filepath.Join(serverPath, relativePath)

	if !strings.HasPrefix(fullPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	const maxFileSize = 10 << 20 // 10MB

	var content []byte
	isGzipped := strings.HasSuffix(fullPath, ".gz")

	fileInfo, err := os.Stat(fullPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "file not found"})
		return
	}
	if fileInfo.Size() > maxFileSize {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "file too large to preview (use download instead)"})
		return
	}

	if isGzipped {
		f, err := os.Open(fullPath)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "file not found"})
			return
		}
		defer f.Close()

		gzReader, err := gzip.NewReader(f)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "corrupted gzip file"})
			return
		}
		defer gzReader.Close()

		content, err = io.ReadAll(gzReader)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": "failed to decompress file"})
			return
		}
	} else {
		content, err = os.ReadFile(fullPath)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "file not found"})
			return
		}
	}

	if !isTextFile(content) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "binary file"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	response := map[string]string{"content": string(content)}
	if isGzipped {
		response["is_gzipped"] = "true"
	}
	json.NewEncoder(w).Encode(response)
}

type FileContentRequest struct {
	Content string `json:"content"`
}

func (h *ServerHandler) WriteFileContent(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "path required"})
		return
	}

	var req FileContentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	relativePath = filepath.Clean("/" + relativePath)
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	fullPath := filepath.Join(serverPath, relativePath)

	if !strings.HasPrefix(fullPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	if err := os.WriteFile(fullPath, []byte(req.Content), 0644); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to write file"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) DeleteFile(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "path required"})
		return
	}

	relativePath = filepath.Clean("/" + relativePath)
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	fullPath := filepath.Join(serverPath, relativePath)

	if !strings.HasPrefix(fullPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	// linked items: delete just removes the link, never the source data
	relPath := strings.TrimPrefix(relativePath, "/")
	if h.fileLinks != nil {
		if l := h.fileLinks.linkAt("server", id, relPath); l != nil {
			h.fileLinks.db.Exec("DELETE FROM file_links WHERE id = ?", l.ID)
		}
		// deleting data other servers link FROM needs explicit force
		dependents := h.fileLinks.dependentsOnSource("server", id, relPath)
		if len(dependents) > 0 && r.URL.Query().Get("force") != "true" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      "other servers link from this path",
				"dependents": dependents,
			})
			return
		}
		for _, d := range dependents {
			h.fileLinks.removeLinkOnDisk(&d)
			h.fileLinks.db.Exec("DELETE FROM file_links WHERE id = ?", d.ID)
		}
	}

	if err := os.RemoveAll(fullPath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to delete"})
		return
	}

	// any links that lived under the deleted path are gone with it
	if h.fileLinks != nil {
		h.fileLinks.sweepLinksUnderPath("server", id, relPath)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "path required"})
		return
	}

	relativePath = filepath.Clean("/" + relativePath)
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	fullPath := filepath.Join(serverPath, relativePath)

	if !strings.HasPrefix(fullPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	file, err := os.Open(fullPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "file not found"})
		return
	}
	defer file.Close()

	// folders go out as a zip
	if info, err := file.Stat(); err == nil && info.IsDir() {
		serveDirAsZip(w, fullPath, filepath.Base(fullPath))
		return
	}

	baseName := filepath.Base(fullPath)
	ext := strings.ToLower(filepath.Ext(baseName))

	contentType := "application/octet-stream"
	contentDisposition := "attachment"

	switch ext {
	case ".png":
		contentType = "image/png"
		contentDisposition = "inline"
	case ".jpg", ".jpeg":
		contentType = "image/jpeg"
		contentDisposition = "inline"
	case ".gif":
		contentType = "image/gif"
		contentDisposition = "inline"
	case ".webp":
		contentType = "image/webp"
		contentDisposition = "inline"
	case ".bmp":
		contentType = "image/bmp"
		contentDisposition = "inline"
	case ".ico":
		contentType = "image/x-icon"
		contentDisposition = "inline"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%s", contentDisposition, baseName))
	io.Copy(w, file)
}

type RenameRequest struct {
	OldPath string `json:"old_path"`
	NewName string `json:"new_name"`
}

func (h *ServerHandler) RenameFile(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	var req RenameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	if req.OldPath == "" || req.NewName == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "old_path and new_name required"})
		return
	}

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	oldPath := filepath.Join(serverPath, filepath.Clean("/"+req.OldPath))
	newPath := filepath.Join(filepath.Dir(oldPath), req.NewName)

	if !strings.HasPrefix(oldPath, serverPath) || !strings.HasPrefix(newPath, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	// renames would strand link rows, so block them on linked paths
	if h.fileLinks != nil {
		relPath := strings.TrimPrefix(filepath.Clean("/"+req.OldPath), "/")
		if h.fileLinks.linkUnder("server", id, relPath) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": "linked items can't be renamed — remove the link first"})
			return
		}
		if dependents := h.fileLinks.dependentsOnSource("server", id, relPath); len(dependents) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": "other servers link from this path — remove those links before renaming"})
			return
		}
	}

	if err := os.Rename(oldPath, newPath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to rename"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) UploadIcon(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	if err := r.ParseMultipartForm(2 << 20); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "file too large (max 2MB)"})
		return
	}

	file, header, err := r.FormFile("icon")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "icon file required"})
		return
	}
	defer file.Close()

	if !strings.HasSuffix(strings.ToLower(header.Filename), ".png") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "icon must be a PNG file"})
		return
	}

	content, err := io.ReadAll(file)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to read file"})
		return
	}

	if !isValidPNGIcon(content) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "icon must be a valid 64x64 PNG image"})
		return
	}

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	iconPath := filepath.Join(serverPath, "server-icon.png")

	if err := os.WriteFile(iconPath, content, 0644); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to save icon"})
		return
	}

	var proxyID sql.NullInt64
	var minimotdLine1, minimotdLine2 sql.NullString
	h.db.QueryRow("SELECT proxy_id, minimotd_line1, minimotd_line2 FROM servers WHERE id = ?", id).Scan(&proxyID, &minimotdLine1, &minimotdLine2)

	if proxyID.Valid && (minimotdLine1.Valid || minimotdLine2.Valid) {
		var proxySanitizedName string
		if err := h.db.QueryRow("SELECT sanitized_name FROM proxies WHERE id = ?", proxyID.Int64).Scan(&proxySanitizedName); err == nil {
			if err := h.minimotdMgr.CopyIcon(proxySanitizedName, sanitizedName, content); err != nil {
				fmt.Printf("Failed to copy icon to MiniMOTD: %v\n", err)
			}

			line1 := ""
			line2 := ""
			if minimotdLine1.Valid {
				line1 = minimotdLine1.String
			}
			if minimotdLine2.Valid {
				line2 = minimotdLine2.String
			}
			if err := h.minimotdMgr.UpdateExtraConfig(proxySanitizedName, sanitizedName, line1, line2, true); err != nil {
				fmt.Printf("Failed to update MiniMOTD extra config with icon: %v\n", err)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (h *ServerHandler) GetIcon(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	err = h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	iconPath := filepath.Join(serverPath, "server-icon.png")

	content, err := os.ReadFile(iconPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "icon not found"})
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(content)
}

func (h *ServerHandler) DeleteIcon(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var name, sanitizedName string
	var proxyID sql.NullInt64
	err = h.db.QueryRow("SELECT name, sanitized_name, proxy_id FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName, &proxyID)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}

	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	iconPath := filepath.Join(serverPath, "server-icon.png")

	if _, err := os.Stat(iconPath); os.IsNotExist(err) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "icon not found"})
		return
	}

	if err := os.Remove(iconPath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to delete icon"})
		return
	}

	if proxyID.Valid {
		var proxySanitizedName string
		if err := h.db.QueryRow("SELECT sanitized_name FROM proxies WHERE id = ?", proxyID.Int64).Scan(&proxySanitizedName); err == nil {
			_ = h.minimotdMgr.DeleteIcon(proxySanitizedName, sanitizedName)

			var minimotdLine1, minimotdLine2 sql.NullString
			h.db.QueryRow("SELECT minimotd_line1, minimotd_line2 FROM servers WHERE id = ?", id).Scan(&minimotdLine1, &minimotdLine2)

			if minimotdLine1.Valid || minimotdLine2.Valid {
				line1 := ""
				line2 := ""
				if minimotdLine1.Valid {
					line1 = minimotdLine1.String
				}
				if minimotdLine2.Valid {
					line2 = minimotdLine2.String
				}
				if err := h.minimotdMgr.UpdateExtraConfig(proxySanitizedName, sanitizedName, line1, line2, false); err != nil {
					fmt.Printf("Failed to update MiniMOTD extra config after icon deletion: %v\n", err)
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func isValidPNGIcon(content []byte) bool {
	if len(content) < 8 {
		return false
	}

	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	for i := 0; i < 8; i++ {
		if content[i] != pngHeader[i] {
			return false
		}
	}

	if len(content) < 33 {
		return false
	}

	width := int(content[16])<<24 | int(content[17])<<16 | int(content[18])<<8 | int(content[19])
	height := int(content[20])<<24 | int(content[21])<<16 | int(content[22])<<8 | int(content[23])

	return width == 64 && height == 64
}

func (h *ServerHandler) getIconPath(id int64, sanitizedName string) *string {
	serverPath := filepath.Join(h.cfg.ServersDir, sanitizedName)
	iconPath := filepath.Join(serverPath, "server-icon.png")

	if _, err := os.Stat(iconPath); err == nil {
		path := fmt.Sprintf("/api/servers/%d/icon", id)
		return &path
	}
	return nil
}

func isTextFile(content []byte) bool {
	if len(content) == 0 {
		return true
	}

	nullCount := 0
	for i, b := range content {
		if b == 0 {
			nullCount++
		}
		if i > 8192 {
			break
		}
	}

	return nullCount == 0
}

func (h *ServerHandler) ListAll() ([]models.Server, error) {
	rows, err := h.db.Query(`
		SELECT id, name, type, version, proxy_id, host_port, ram_mb, domain,
		       backup_interval_days, scheduled_start, scheduled_stop,
		       status, canvas_x, canvas_y, start_on_boot, created_at, updated_at
		FROM servers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var servers []models.Server
	for rows.Next() {
		var s models.Server
		var scheduledStart, scheduledStop, domain sql.NullString
		var hostPort sql.NullInt64
		var proxyID sql.NullInt64
		if err := rows.Scan(&s.ID, &s.Name, &s.Type, &s.Version, &proxyID, &hostPort, &s.RAMMB, &domain,
			&s.BackupIntervalDays, &scheduledStart, &scheduledStop,
			&s.Status, &s.CanvasX, &s.CanvasY, &s.StartOnBoot, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		if proxyID.Valid {
			s.ProxyID = &proxyID.Int64
		}
		if hostPort.Valid {
			port := int(hostPort.Int64)
			s.HostPort = &port
		}
		if domain.Valid {
			s.Domain = &domain.String
		}
		if scheduledStart.Valid {
			s.ScheduledStart = &scheduledStart.String
		}
		if scheduledStop.Valid {
			s.ScheduledStop = &scheduledStop.String
		}
		servers = append(servers, s)
	}
	return servers, nil
}

func (h *ServerHandler) StopByID(id int64) error {
	var name, sanitizedName string
	err := h.db.QueryRow("SELECT name, sanitized_name FROM servers WHERE id = ?", id).Scan(&name, &sanitizedName)
	if err != nil {
		return err
	}

	ctx := context.Background()
	timeout := 30
	if err := h.docker.StopContainer(ctx, sanitizedName, &timeout); err != nil {
		if !strings.Contains(err.Error(), "No such container") {
			return err
		}
	}

	h.db.Exec("UPDATE servers SET status = 'stopped', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)
	return nil
}

func (h *ServerHandler) StartByID(id int64) error {
	var name, sanitizedName, serverType, version string
	var ramMB int
	var hostPort sql.NullInt64
	var udpPort sql.NullInt64
	var jvmFlags sql.NullString
	var javaOverride sql.NullString
	err := h.db.QueryRow(`
		SELECT name, sanitized_name, type, version, ram_mb, host_port, udp_port, jvm_flags, java_override FROM servers WHERE id = ?`, id).
		Scan(&name, &sanitizedName, &serverType, &version, &ramMB, &hostPort, &udpPort, &jvmFlags, &javaOverride)
	if err != nil {
		return err
	}

	port := 0
	if hostPort.Valid {
		port = int(hostPort.Int64)
	}

	jvmFlagsStr := ""
	if jvmFlags.Valid {
		jvmFlagsStr = jvmFlags.String
	}

	javaOverrideStr := ""
	if javaOverride.Valid {
		javaOverrideStr = javaOverride.String
	}

	if ok, reason := CheckRAMBudget(h.docker, h.cfg, ramMB, 0); !ok {
		return fmt.Errorf("cannot start %s: %s", name, reason)
	}

	cfg := &docker.ServerContainerConfig{
		Name:         sanitizedName,
		ServerType:   serverType,
		Version:      version,
		RAMMB:        ramMB,
		JVMFlags:     jvmFlagsStr,
		JavaOverride: javaOverrideStr,
		ServerPath:   filepath.Join(h.cfg.HostServersDir, sanitizedName),
		NetworkName:  h.cfg.NetworkName,
		HostPort:     port,
		UDPPort:      getUDPPort(udpPort),
		ExtraMounts:  LinksToMounts(h.db, h.cfg.ServersDir, h.cfg.HostServersDir, "server", id),
	}

	ctx := context.Background()
	if err := h.docker.StartContainer(ctx, sanitizedName, cfg); err != nil {
		return err
	}

	h.db.Exec("UPDATE servers SET status = 'running', updated_at = CURRENT_TIMESTAMP WHERE id = ?", id)
	return nil
}
