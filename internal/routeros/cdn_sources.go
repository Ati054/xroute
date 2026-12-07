package routeros

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/Ati054/xroute/internal/cdnfeed"
	"github.com/Ati054/xroute/internal/managedidentity"
)

// SyncCDNSources updates only one provider-owned static IPv4 list. The caller
// serializes this with Apply/rollback. New addresses are added before stale
// ones are removed; an interrupted preparation never empties the live list.
func (client *Client) SyncCDNSources(ctx context.Context, provider string, values []string) error {
	p, ok := cdnfeed.Lookup(provider)
	if !ok {
		return errors.New("unsupported managed CDN source list")
	}
	values, err := cdnfeed.Validate(values)
	if err != nil {
		return err
	}
	name := cdnfeed.ListName(p.ID)
	if p.ID == "cloudflare" {
		name = "SB_CDN_CLOUDFLARE_V4"
	}
	prefix := managedidentity.Literal("XROUTE CDN ") + p.ID + " "
	digest := sha256.Sum256([]byte(strings.Join(values, "\n")))
	comment := prefix + hex.EncodeToString(digest[:])[:12]
	rows, err := client.List(ctx, "/rest/ip/firewall/address-list")
	if err != nil {
		return err
	}
	missing, obsolete, err := cdnSourceChanges(rows, name, prefix, values)
	if err != nil || len(missing)+len(obsolete) == 0 {
		return err
	}
	guard := fmt.Sprintf(`:foreach row in=[/ip/firewall/address-list/find where list="%s"] do={ :if ([:pick [/ip/firewall/address-list/get $row comment] 0 %d] != "%s") do={ :error "unowned CDN source entry" } }`, name, len(prefix), prefix)
	// Unchanged entries already have verified ownership. Rewriting all their
	// comments can exceed RouterOS' per-command execution limit on a refresh.
	for batch := range slices.Chunk(missing, 100) {
		// Do not name the loop variable `address`: inside RouterOS `find where`
		// that collides with the address property, turns address=$address into a
		// row-field comparison and makes every item after the first reuse row 1.
		source := guard + "\n" + fmt.Sprintf(`:foreach cidr in={"%s"} do={ :if ([:len [/ip/firewall/address-list/find where list="%s" and address=$cidr]] = 0) do={ /ip/firewall/address-list/add list="%s" address=$cidr comment="%s" } }`, cdnScriptCIDRs(batch), name, name, comment)
		if err := client.runCDNSourceScript(ctx, source); err != nil {
			return fmt.Errorf("add CDN sources: %w", err)
		}
	}
	// A successful REST script response is not proof of RouterOS execution.
	// Verify every desired address before permitting any stale-entry removal.
	rows, err = client.List(ctx, "/rest/ip/firewall/address-list")
	if err != nil {
		return err
	}
	missing, obsolete, err = cdnSourceChanges(rows, name, prefix, values)
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		return errors.New("CDN source preparation was not confirmed")
	}
	if len(obsolete) == 0 {
		return nil
	}
	for batch := range slices.Chunk(obsolete, 100) {
		source := guard + "\n" + fmt.Sprintf(`:foreach cidr in={"%s"} do={ :foreach row in=[/ip/firewall/address-list/find where list="%s" and address=$cidr] do={ /ip/firewall/address-list/remove $row } }`, cdnScriptCIDRs(batch), name)
		if err := client.runCDNSourceScript(ctx, source); err != nil {
			return fmt.Errorf("remove obsolete CDN sources: %w", err)
		}
	}
	rows, err = client.List(ctx, "/rest/ip/firewall/address-list")
	if err != nil {
		return err
	}
	missing, obsolete, err = cdnSourceChanges(rows, name, prefix, values)
	if err != nil {
		return err
	}
	if len(missing)+len(obsolete) != 0 {
		return errors.New("CDN source update was not confirmed")
	}
	return nil
}

func cdnSourceChanges(rows []map[string]any, name, prefix string, values []string) (missing, obsolete []string, err error) {
	wanted := map[string]bool{}
	for _, value := range values {
		wanted[value] = true
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if text(row["list"]) != name {
			continue
		}
		address := cdnRowAddress(row)
		if !strings.HasPrefix(text(row["comment"]), prefix) || text(row["dynamic"]) == "true" || row["dynamic"] == true || text(row["disabled"]) == "true" || row["disabled"] == true {
			return nil, nil, errors.New("CDN source list contains an unowned, disabled, or dynamic entry")
		}
		if address == "" {
			return nil, nil, errors.New("CDN source list contains an invalid IPv4 entry")
		}
		if seen[address] {
			return nil, nil, errors.New("CDN source list contains duplicate entries")
		}
		seen[address] = true
		if !wanted[address] {
			obsolete = append(obsolete, address)
		}
	}
	for _, value := range values {
		if !seen[value] {
			missing = append(missing, value)
		}
	}
	slices.Sort(obsolete)
	return missing, obsolete, nil
}

func cdnRowAddress(row map[string]any) string {
	value := text(row["address"])
	if p, err := netip.ParsePrefix(value); err == nil && p.Addr().Is4() {
		return p.Masked().String()
	}
	if a, err := netip.ParseAddr(value); err == nil && a.Is4() {
		return netip.PrefixFrom(a, 32).String()
	}
	return ""
}

func cdnScriptCIDRs(values []string) string {
	wireValues := make([]string, len(values))
	for i, value := range values {
		wireValues[i] = strings.TrimSuffix(value, "/32")
	}
	return strings.Join(wireValues, `";"`)
}

func (client *Client) runCDNSourceScript(ctx context.Context, source string) error {
	if len(source) > maxDirectScriptBytes {
		return errors.New("CDN source batch exceeds RouterOS script limit")
	}
	name, err := managedScriptName("apply", source)
	if err != nil {
		return err
	}
	id, err := client.installManagedScript(ctx, name, source)
	if err != nil {
		return fmt.Errorf("install RouterOS batch: %w", err)
	}
	_, runErr := client.requestAction(ctx, http.MethodPost, "/rest/system/script/run", map[string]any{".id": id})
	// Exact content-addressed script installed above, never a broad cleanup.
	_, cleanupErr := client.request(ctx, http.MethodDelete, "/rest/system/script/"+routerOSResourceID(id), nil)
	if runErr != nil {
		runErr = fmt.Errorf("run RouterOS batch: %w", runErr)
	}
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("remove RouterOS batch: %w", cleanupErr)
	}
	return errors.Join(runErr, cleanupErr)
}
