/*
 * Copyright (c) 2026 Gilles DUBOIS
 *
 * Permission to use, copy, modify, and distribute this software for any
 * purpose with or without fee is hereby granted, provided that the above
 * copyright notice and this permission notice appear in all copies.
 *
 * THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
 * WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
 * MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
 * ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
 * WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
 * ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
 * OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
 */

package importer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"path"
	"strconv"
	"strings"
	"time"

	integration "github.com/PlakarKorp/integration-sdk"
	"github.com/PlakarKorp/integration-sdk/location"
	"github.com/gillesdubois/plakar-integration-proxmox/internal/proxmox"
)

type ProxmoxImporter struct {
	cfg    *proxmox.Config
	client *proxmox.Client
	vmid   int
}

const protocolName = "proxmox+backup"

func init() {
	if err := integration.RegisterImporter(protocolName, 0, NewProxmoxImporter); err != nil {
		panic(err)
	}
}

func NewProxmoxImporter(ctx context.Context, opts *integration.Options, name string, config map[string]string) (integration.Importer, error) {
	cfg, err := proxmox.ParseConfig(config)
	if err != nil {
		return nil, err
	}

	vmid, err := parseVMID(config)
	if err != nil {
		return nil, err
	}

	client, err := proxmox.NewClient(cfg)
	if err != nil {
		return nil, err
	}

	return &ProxmoxImporter{
		cfg:    cfg,
		client: client,
		vmid:   vmid,
	}, nil
}

func (p *ProxmoxImporter) Origin() string        { return p.cfg.Origin() }
func (p *ProxmoxImporter) Type() string          { return protocolName }
func (p *ProxmoxImporter) Root() string          { return "/" }
func (p *ProxmoxImporter) Flags() location.Flags { return location.FLAG_STREAM }

func (p *ProxmoxImporter) Ping(ctx context.Context) error {
	if err := p.client.Ping(ctx); err != nil {
		return err
	}
	return p.preflight(ctx)
}

func (p *ProxmoxImporter) preflight(ctx context.Context) error {
	if err := p.client.CheckCommands(ctx, "pvesh", "vzdump"); err != nil {
		return err
	}
	return p.client.CheckNode(ctx)
}

func (p *ProxmoxImporter) Import(ctx context.Context, records chan<- *integration.Record, _ <-chan *integration.Result) (map[string]string, error) {
	defer close(records)

	if err := p.preflight(ctx); err != nil {
		return nil, err
	}

	if err := p.checkProvider(ctx); err != nil {
		return nil, err
	}

	return nil, p.importVM(ctx, records, p.vmid)
}

func (p *ProxmoxImporter) Close(ctx context.Context) error {
	return p.client.Close()
}

func (p *ProxmoxImporter) importVM(ctx context.Context, records chan<- *integration.Record, vmid int) error {
	vmType, err := p.client.VMType(ctx, vmid)
	if err != nil {
		return err
	}

	if vmType == "qemu" {
		return p.importVMProvider(ctx, records, vmid)
	}

	configData, err := p.client.ReadLXCConfig(ctx, vmid)
	if err != nil {
		return err
	}
	pool, err := p.client.VMPool(ctx, vmid)
	if err != nil {
		return err
	}

	record, archiveName := p.buildBackupRecord(ctx, vmid)
	if err := p.emitRecord(ctx, records, record); err != nil {
		return err
	}
	if err := p.emitSidecar(ctx, records, proxmox.SidecarFilename(archiveName, proxmox.SidecarLXC), configData); err != nil {
		return err
	}
	if pool == "" {
		return nil
	}
	return p.emitSidecar(ctx, records, proxmox.SidecarFilename(archiveName, proxmox.SidecarPool), []byte(pool))
}

func (p *ProxmoxImporter) checkProvider(ctx context.Context) error {
	if vmType, err := p.client.VMType(ctx, p.vmid); err == nil && vmType == "qemu" {
		return p.client.CheckProvider(ctx)
	}
	return nil
}

func (p *ProxmoxImporter) importVMProvider(ctx context.Context, records chan<- *integration.Record, vmid int) error {
	pool, err := p.client.VMPool(ctx, vmid)
	if err != nil {
		return err
	}
	config, err := p.client.ReadQEMUConfig(ctx, vmid)
	if err != nil {
		return err
	}
	devices := proxmox.ProviderDevices(config)
	if len(devices) == 0 {
		return fmt.Errorf("qemu %d has no disk to back up", vmid)
	}

	recs := p.client.ProviderBackup(ctx, vmid, pool, devices)
	for i, rec := range recs {
		if err := p.emitRecord(ctx, records, newRecord(path.Join("/", rec.File), -1, rec.Reader)); err != nil {
			for _, rest := range recs[i+1:] {
				_ = rest.Reader.Close()
			}
			return err
		}
	}
	return nil
}

func (p *ProxmoxImporter) buildBackupRecord(ctx context.Context, vmid int) (*integration.Record, string) {
	archiveName, reader := p.client.BackupLXCStream(ctx, vmid)

	return &integration.Record{
		Pathname: path.Join("/", archiveName),
		FileInfo: integration.FileInfo{
			Lname:    archiveName,
			Lsize:    -1,
			Lmode:    0600,
			LmodTime: time.Now(),
			Ldev:     1,
		},
		Reader: reader,
	}, archiveName
}

func (p *ProxmoxImporter) emitSidecar(ctx context.Context, records chan<- *integration.Record, name string, data []byte) error {
	return p.emitRecord(ctx, records, newRecord(path.Join("/", name), int64(len(data)), io.NopCloser(bytes.NewReader(data))))
}

func newRecord(pathname string, size int64, reader io.ReadCloser) *integration.Record {
	return &integration.Record{
		Pathname: pathname,
		FileInfo: integration.FileInfo{
			Lname:    path.Base(pathname),
			Lsize:    size,
			Lmode:    0600,
			LmodTime: time.Now(),
			Ldev:     1,
		},
		Reader: reader,
	}
}

func (p *ProxmoxImporter) emitRecord(ctx context.Context, records chan<- *integration.Record, record *integration.Record) error {
	select {
	case <-ctx.Done():
		_ = record.Close()
		return ctx.Err()
	case records <- record:
	}
	return nil
}

func parseVMID(config map[string]string) (int, error) {
	// The control plane keeps sending options a source was created with, so
	// removed ones must not fail the backup.
	for _, key := range []string{"pool", "all"} {
		if _, ok := config[key]; ok {
			log.Printf("option %q is no longer supported and is ignored: back up one VM/CT per snapshot with vmid", key)
		}
	}

	vmidStr := strings.TrimSpace(config["vmid"])
	if vmidStr == "" {
		return 0, fmt.Errorf("missing vmid: set vmid=<id> to choose the VM/CT to back up")
	}
	vmid, err := strconv.Atoi(vmidStr)
	if err != nil || vmid <= 0 {
		return 0, fmt.Errorf("invalid vmid: %s", vmidStr)
	}
	return vmid, nil
}
