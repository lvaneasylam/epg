// Package store 提供 MySQL 5.6 兼容的数据访问层。
//
// 兼容性要点：
//   - utf8mb4 下 InnoDB 索引前缀最长 767 字节（innodb_large_prefix 默认关闭），
//     因此参与索引的列宽均受控：source(48)+xmltv_id(128)、name(128)
//   - 不使用 JSON / CHECK 等 5.6 不支持的特性
//   - 大量删除使用 DELETE ... LIMIT 分批执行
package store

import (
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Store MySQL 数据访问入口。
type Store struct {
	db *sql.DB

	// snap 频道元数据快照（进程内缓存）：读路径（FindChannel/timeline 回源）
	// 免去每请求的元数据 WAN 查询；写路径触发后台强制刷新、旧快照续供，
	// TTL 兜底跨进程变更（见 snapshot.go）。
	snap         atomic.Pointer[channelSnapshot]
	snapMu       sync.Mutex  // 快照重建互斥
	refreshing   atomic.Bool // 后台刷新单飞标记（合并连续触发）
	pendingForce atomic.Bool // 单飞期间到达的强制刷新标记（循环补跑）
}

// Open 建立连接池并强制统一 DSN 关键参数（parseTime、loc=配置时区），保证
// DATETIME 与 Go time.Time 的时区换算一致。
// 目标库不存在时自动创建（幂等，utf8mb4），免去部署前的手工建库步骤。
func Open(dsn string, tz *time.Location, maxOpen, maxIdle int) (*Store, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("无效的 MySQL DSN: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = tz
	cfg.Params = map[string]string{"charset": "utf8mb4"}

	if dbName := cfg.DBName; dbName != "" {
		cfg.DBName = "" // 不指定库先连服务端，用于自动建库
		admin, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			return nil, err
		}
		_, err = admin.Exec("CREATE DATABASE IF NOT EXISTS `" + dbName +
			"` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci")
		admin.Close()
		if err != nil {
			return nil, fmt.Errorf("自动建库 %s 失败（账号可能缺少 CREATE 权限，可先手动执行 "+
				"CREATE DATABASE %s DEFAULT CHARACTER SET utf8mb4）: %w", dbName, dbName, err)
		}
		cfg.DBName = dbName
	}

	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(time.Hour)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("MySQL 连接失败: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭连接池。
func (s *Store) Close() error { return s.db.Close() }

// Migrate 建表（幂等），无需 ORM，纯 SQL 最可控。
// 注意：驱动默认不支持多语句，逐条执行。
func (s *Store) Migrate() error {
	schema := []string{
		`CREATE TABLE IF NOT EXISTS epg_channels (
  id         INT UNSIGNED  NOT NULL AUTO_INCREMENT,
  source     VARCHAR(48)   NOT NULL COMMENT '所属源名称',
  priority   INT           NOT NULL DEFAULT 0 COMMENT '源优先级，越小越优先',
  xmltv_id   VARCHAR(128)  NOT NULL COMMENT 'XMLTV channel id',
  name       VARCHAR(128)  NOT NULL COMMENT '频道显示名，对外查询键',
  search_key VARCHAR(128)  NOT NULL DEFAULT '' COMMENT '搜索键：小写去空白去台/频道尾缀（宽松查找用）',
  icon       VARCHAR(512)  NOT NULL DEFAULT '',
  updated_at DATETIME      NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_source_xmltv (source, xmltv_id),
  KEY idx_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS epg_programmes (
  id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  channel_id INT UNSIGNED    NOT NULL,
  start      DATETIME        NOT NULL,
  stop       DATETIME        NOT NULL,
  title      VARCHAR(255)    NOT NULL,
  sub_title  VARCHAR(255)    NOT NULL DEFAULT '',
  descr      TEXT            NULL,
  category   VARCHAR(128)    NOT NULL DEFAULT '',
  PRIMARY KEY (id),
  UNIQUE KEY uk_channel_start (channel_id, start),
  KEY idx_start (start)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS epg_sources (
  id           INT UNSIGNED  NOT NULL AUTO_INCREMENT,
  name         VARCHAR(48)   NOT NULL,
  url          VARCHAR(512)  NOT NULL,
  priority     INT           NOT NULL DEFAULT 10,
  interval_min INT           NOT NULL DEFAULT 0 COMMENT '独立同步间隔(分钟)，0用全局',
  enabled      TINYINT       NOT NULL DEFAULT 1,
  created_at   DATETIME      NOT NULL,
  updated_at   DATETIME      NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS epg_bindings (
  id                INT UNSIGNED NOT NULL AUTO_INCREMENT,
  channel_name      VARCHAR(128) NOT NULL COMMENT '对外频道名',
  target_channel_id INT UNSIGNED NOT NULL COMMENT '锁定的 epg_channels.id',
  created_at        DATETIME     NOT NULL,
  updated_at        DATETIME     NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_channel_name (channel_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS epg_hidden_channels (
  channel_name VARCHAR(128) NOT NULL COMMENT '对外频道名（存在即隐藏，不在首页时间轴显示）',
  created_at   DATETIME     NOT NULL,
  PRIMARY KEY (channel_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS epg_icon_bindings (
  channel_name VARCHAR(128) NOT NULL COMMENT '对外频道名（查询键）',
  icon_path    VARCHAR(255) NOT NULL COMMENT '图标相对路径，相对 icon 目录（斜杠分隔）',
  created_at   DATETIME     NOT NULL,
  updated_at   DATETIME     NOT NULL,
  PRIMARY KEY (channel_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}
	for _, ddl := range schema {
		if _, err := s.db.Exec(ddl); err != nil {
			return fmt.Errorf("建表失败: %w", err)
		}
	}
	return s.migrateSearchKey()
}

// migrateSearchKey 为存量库补 epg_channels.search_key 列并回填
// （MySQL 5.6 无 ADD COLUMN IF NOT EXISTS，查 information_schema 判断）。
// 加列带 DEFAULT ” 不动存量数据；回填只写新列。若日后归一化规则变更，
// 重刷全表：UPDATE epg_channels SET search_key=” 后重启即自动回填。
func (s *Store) migrateSearchKey() error {
	var n int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM information_schema.COLUMNS
		 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'epg_channels'
		   AND COLUMN_NAME = 'search_key'`).Scan(&n); err != nil {
		return fmt.Errorf("检查 search_key 列失败: %w", err)
	}
	if n == 0 {
		if _, err := s.db.Exec(
			`ALTER TABLE epg_channels
			 ADD COLUMN search_key VARCHAR(128) NOT NULL DEFAULT ''
			 COMMENT '搜索键：小写去空白去台/频道尾缀（宽松查找用）' AFTER name`); err != nil {
			return fmt.Errorf("加 search_key 列失败: %w", err)
		}
	}
	// 幂等回填：只补空串行（加列后全表；规则重刷后为差异行），
	// SearchKey 本身为空串的极端脏名不构成死循环——单趟扫描不迭代到收敛
	rows, err := s.db.Query(`SELECT id, name FROM epg_channels WHERE search_key = ''`)
	if err != nil {
		return fmt.Errorf("回填 search_key 读取失败: %w", err)
	}
	type row struct {
		id   int64
		name string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.name); err != nil {
			rows.Close()
			return fmt.Errorf("回填 search_key 读取失败: %w", err)
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("回填 search_key 读取失败: %w", err)
	}
	for _, r := range pending {
		if _, err := s.db.Exec(
			`UPDATE epg_channels SET search_key = ? WHERE id = ?`, SearchKey(r.name), r.id); err != nil {
			return fmt.Errorf("回填 search_key 写入失败(id=%d): %w", r.id, err)
		}
	}
	return nil
}
