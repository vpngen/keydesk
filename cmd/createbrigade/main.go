package main

import (
	"encoding/base32"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/vpngen/keydesk/kdlib"
	"github.com/vpngen/keydesk/keydesk"
	"github.com/vpngen/keydesk/keydesk/storage"
	"github.com/vpngen/keydesk/vpnapi"
	"github.com/vpngen/vpngine/naclkey"
)

// proFlag - registered in parseArgs, applied in main after the brigade is
// created, so the CreateBrigade path itself stays untouched.
var proFlag *bool

// proStateFlag / proUntilFlag - the PRO state the brigade starts with and the
// end of that period, for a brigade born PRO (the ministry's procreate sends
// "-pro -pro-state trial -pro-until <RFC 3339>"); without them -pro means
// paid with no end, as before.
var (
	proStateFlag *string
	proUntilFlag *string
)

// countryFlag - keydesk look of the new brigade (ru default, kg); applied after creation like proFlag.
var countryFlag *string

// Args errors.
var (
	ErrInvalidEndpointIPv4 = errors.New("invalid ip4 endpoint")
	ErrInvalidDNS4         = errors.New("invalid dns ip4 endpoint")
	ErrInvalidDNS6         = errors.New("invalid dns ip6 endpoint")
	ErrInvalidNetCGNAT     = errors.New("invalid cgnat net")
	ErrInvalidNetULA       = errors.New("invalid ula net")
	ErrInvalidKeydeskIPv6  = errors.New("invalid keydesk ip6 endpoint")
	ErrInvalidPort         = errors.New("port < 1024")
	ErrInvalidDomainName   = errors.New("invalid domain name")
	ErrOutlineAndWgPort    = errors.New("outline and wg port must be different")
	ErrBadProState         = errors.New("bad pro state")
)

func parseArgs() (*storage.ConfigsImplemented, *storage.BrigadeConfig, netip.AddrPort, string, string, storage.Mode, uint, bool, error) {
	var (
		config        = &storage.BrigadeConfig{}
		dbdir, etcdir string
		id            string
		addrPort      netip.AddrPort
	)

	sysUser, err := user.Current()
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("cannot define user: %w", err)
	}

	endpointIPv4 := flag.String("ep4", "", "endpointIPv4")
	dnsIPv4 := flag.String("dns4", "", "dnsIPv4")
	dnsIPv6 := flag.String("dns6", "", "dnsIPv6")
	IPv4CGNAT := flag.String("int4", "", "IPv4CGNAT")
	IPv6ULA := flag.String("int6", "", "IPv6ULA")
	keydeskIPv6 := flag.String("kd6", "", "keydeskIPv6")
	// optional
	port := flag.Int("p", 0, "port, 0 is random")
	outlinePort := flag.Int("op", 0, "outline port, 0 is random")
	domainName := flag.String("dn", "", "domainName")
	// !!! is the flags below only for debug?
	brigadeID := flag.String("id", "", "brigadier_id")
	etcDir := flag.String("c", "", "Dir for config files (for test). Default: "+keydesk.DefaultEtcDir)
	filedbDir := flag.String("d", "", "Dir for db files (for test). Default: "+storage.DefaultHomeDir+"/<BrigadeID>")
	addr := flag.String("a", vpnapi.TemplatedAddrPort, "API endpoint address:port")

	wgcCfgs := flag.String("wg", "native,amnezia", "Wireguard configs (native,amnezia)")
	ovcCfgs := flag.String("ovc", "", "OpenVPN over Cloak configs (amnezia)")
	ipsecCfgs := flag.String("ipsec", "", "IPSec configs (text,mobileconfig,ps)")
	outlineCfgs := flag.String("outline", "", "Outline configs (access_key)")
	proto0Cfgs := flag.String("proto0", "", "Protocol0 configs (access_key)")

	vip := flag.Bool("vip", false, "VIP brigade")
	proFlag = flag.Bool("pro", false, "PRO brigade")
	proStateFlag = flag.String("pro-state", "", "PRO state to start with: trial | paid (default paid)")
	proUntilFlag = flag.String("pro-until", "", "end of the PRO period, RFC 3339 (UTC); default none")
	countryFlag = flag.String("country", "", "brigade country code for the keydesk look: ru (default) or kg")

	mode := flag.String("mode", storage.ModeBrigade, "mode (brigade or vgsocket)")
	maxUsers := flag.Uint("maxusers", storage.MaxUsers, "max users, only valid in vgsocket mode")

	flag.Parse()

	vpnCfgs := storage.NewConfigsImplemented()

	if *wgcCfgs != "" {
		vpnCfgs.AddWg(*wgcCfgs)
	}

	if *ovcCfgs != "" {
		vpnCfgs.AddOvc(*ovcCfgs)
	}

	if *ipsecCfgs != "" {
		vpnCfgs.AddIPSec(*ipsecCfgs)
	}

	if *outlineCfgs != "" {
		vpnCfgs.AddOutline(*outlineCfgs)
	}

	if *proto0Cfgs != "" {
		vpnCfgs.AddProto0(*proto0Cfgs)
	}

	if *port != 0 && *port == *outlinePort {
		return nil, nil, addrPort, "", "", "", 0, false, ErrOutlineAndWgPort
	}

	config.EndpointPort = uint16(*port)
	if config.EndpointPort == 0 {
		config.EndpointPort = uint16(rand.Int31n(keydesk.HighWireguardPort-keydesk.LowWireguardPort) + keydesk.LowWireguardPort)
	}

	config.OutlinePort = uint16(*outlinePort)
	if config.OutlinePort == 0 || config.OutlinePort == config.EndpointPort {
		for {
			config.OutlinePort = uint16(rand.Int31n(keydesk.HighOutlinePort-keydesk.LowOutlinePort) + keydesk.LowOutlinePort)
			if config.OutlinePort != config.EndpointPort {
				break
			}
		}
	}

	if config.EndpointPort <= keydesk.LowLimitPort {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("port: %d: %w", config.EndpointPort, ErrInvalidPort)
	}

	config.EndpointDomain = *domainName
	if config.EndpointDomain != "" && !kdlib.IsDomainNameValid(config.EndpointDomain) {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("domain: %s: %w", config.EndpointDomain, ErrInvalidDomainName)
	}

	if *filedbDir != "" {
		dbdir, err = filepath.Abs(*filedbDir)
		if err != nil {
			return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("dbdir dir: %w", err)
		}
	}

	if *etcDir != "" {
		etcdir, err = filepath.Abs(*etcDir)
		if err != nil {
			return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("etcdir dir: %w", err)
		}
	}

	switch *brigadeID {
	case "", sysUser.Username:
		id = sysUser.Username

		if *filedbDir == "" {
			dbdir = filepath.Join(storage.DefaultHomeDir, id)
		}

		if *etcDir == "" {
			etcdir = keydesk.DefaultEtcDir
		}

	default:
		id = *brigadeID

		cwd, err := os.Getwd()
		if err == nil {
			cwd, _ = filepath.Abs(cwd)
		}

		if *filedbDir == "" {
			dbdir = cwd
		}

		if *etcDir == "" {
			etcdir = cwd
		}

	}

	// brigadeID must be base32 decodable.
	binID, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(id)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("id base32: %s: %w", id, err)
	}

	_, err = uuid.FromBytes(binID)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("id uuid: %s: %w", id, err)
	}

	config.BrigadeID = id

	// endpointIPv4 must be v4 and Global Unicast IP.
	ip, err := netip.ParseAddr(*endpointIPv4)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("ep4: %s: %w", *endpointIPv4, err)
	}

	if !ip.Is4() || !ip.IsGlobalUnicast() {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("ep4 ip4: %s: %w", ip, ErrInvalidEndpointIPv4)
	}

	config.EndpointIPv4 = ip

	// dnsIPv4 must be v4 IP
	ip, err = netip.ParseAddr(*dnsIPv4)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("dns4: %s: %w", *dnsIPv4, err)
	}

	if !ip.Is4() {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("dns4 ip4: %s: %w", ip, ErrInvalidDNS4)
	}

	config.DNSIPv4 = ip

	// dnsIPv6 must be v6 IP
	ip, err = netip.ParseAddr(*dnsIPv6)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("dns6: %s: %w", *dnsIPv6, err)
	}

	if !ip.Is6() {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("dns6 ip6: %s: %w", ip, ErrInvalidDNS6)
	}

	config.DNSIPv6 = ip

	cgnatPrefix := netip.MustParsePrefix(keydesk.CGNATPrefix)

	// IPv4CGNAT must be v4 and private Network.
	pref, err := netip.ParsePrefix(*IPv4CGNAT)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("int4: %s: %w", *IPv4CGNAT, err)
	}

	if cgnatPrefix.Bits() < pref.Bits() && !cgnatPrefix.Overlaps(pref) {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("int4 ip4: %s: %w", ip, ErrInvalidNetCGNAT)
	}

	config.IPv4CGNAT = pref

	ulaPrefix := netip.MustParsePrefix(keydesk.ULAPrefix)

	// IPv6ULA must be v6 and private Network.
	pref, err = netip.ParsePrefix(*IPv6ULA)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("int6: %s: %w", *IPv6ULA, err)
	}

	if ulaPrefix.Bits() < pref.Bits() && !ulaPrefix.Overlaps(pref) {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("int6 ip6: %s: %w", ip, ErrInvalidNetULA)
	}

	config.IPv6ULA = pref

	// keydeskIPv6 must be v6 and private Network.
	ip, err = netip.ParseAddr(*keydeskIPv6)
	if err != nil {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("kd6: %s: %w", *keydeskIPv6, err)
	}

	if !ulaPrefix.Contains(ip) {
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("kd6 ip6: %s: %w", ip, ErrInvalidKeydeskIPv6)
	}

	config.KeydeskIPv6 = ip

	if *addr != "-" {
		addrPort, err = netip.ParseAddrPort(*addr)
		if err != nil {
			return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("api addr: %w", err)
		}
	}

	switch *mode {
	case storage.ModeBrigade:
	case storage.ModeVGSocket:
		if *maxUsers > storage.MaxUsers {
			return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("max users is %d", storage.MaxUsers)
		}
	default:
		return nil, nil, addrPort, "", "", "", 0, false, fmt.Errorf("invalid mode %q", *mode)
	}

	return vpnCfgs, config, addrPort, etcdir, dbdir, *mode, *maxUsers, *vip, nil
}

func main() {
	vpnCfgs, config, addr, etcDir, dbDir, mode, maxUsers, vip, err := parseArgs()
	if err != nil {
		flag.PrintDefaults()
		log.Fatalf("Can't parse args: %s", err)
	}

	routerPublicKey, shufflerPublicKey, err := readPubKeys(etcDir)
	if err != nil {
		log.Fatalln(err)
	}

	db := &storage.BrigadeStorage{
		BrigadeID:       config.BrigadeID,
		BrigadeFilename: filepath.Join(dbDir, storage.BrigadeFilename),
		BrigadeSpinlock: filepath.Join(dbDir, storage.BrigadeSpinlockFilename),
		APIAddrPort:     addr,
		BrigadeStorageOpts: storage.BrigadeStorageOpts{
			MaxUsers:               keydesk.MaxUsers,
			MonthlyQuotaRemaining:  keydesk.MonthlyQuotaRemaining,
			MaxUserInctivityPeriod: keydesk.DefaultMaxUserInactivityPeriod,
		},
	}
	if err := db.SelfCheck(); err != nil {
		log.Fatalf("Storage check error: %s", err)
	}

	// just do it.
	if err := keydesk.CreateBrigade(db, vpnCfgs, config, &routerPublicKey, &shufflerPublicKey, mode, maxUsers, vip); err != nil {
		log.Fatalf("Can't create brigade: %s\n", err)
	}

	// Kept out of CreateBrigade on purpose: PRO is an add-on flag, the
	// creation path stays identical for free/VIP brigades.
	if proFlag != nil && *proFlag {
		state, until, err := proInitial(stringFlag(proStateFlag), stringFlag(proUntilFlag))
		if err != nil {
			log.Fatalf("Bad PRO flags: %s\n", err)
		}

		if err := db.SetProState(state, until); err != nil {
			log.Fatalf("Can't set PRO: %s\n", err)
		}
	}

	if countryFlag != nil && *countryFlag != "" {
		if err := db.SetCountry(*countryFlag); err != nil {
			log.Fatalf("Can't set country: %s\n", err)
		}
	}
}

func readPubKeys(path string) ([naclkey.NaclBoxKeyLength]byte, [naclkey.NaclBoxKeyLength]byte, error) {
	empty := [naclkey.NaclBoxKeyLength]byte{}

	routerPublicKey, err := naclkey.ReadPublicKeyFile(filepath.Join(path, keydesk.RouterPublicKeyFilename))
	if err != nil {
		return empty, empty, fmt.Errorf("router key: %w", err)
	}

	shufflerPublicKey, err := naclkey.ReadPublicKeyFile(filepath.Join(path, keydesk.ShufflerPublicKeyFilename))
	if err != nil {
		return empty, empty, fmt.Errorf("shuffler key: %w", err)
	}

	return routerPublicKey, shufflerPublicKey, nil
}

func stringFlag(f *string) string {
	if f == nil {
		return ""
	}

	return *f
}

// proInitial - the state and period end a brigade created with -pro starts
// with: trial or paid (default paid), until RFC 3339 or none. An inactive
// state makes no sense at birth and is refused.
func proInitial(state, until string) (string, time.Time, error) {
	if strings.TrimSpace(state) == "" {
		state = storage.ProStatePaid
	}

	normalized, err := storage.NormalizeProState(state)
	if err != nil {
		return "", time.Time{}, err
	}

	if !storage.IsProStateActive(normalized) {
		return "", time.Time{}, fmt.Errorf("%w: a new brigade cannot start in state %q", ErrBadProState, normalized)
	}

	if strings.TrimSpace(until) == "" {
		return normalized, time.Time{}, nil
	}

	t, err := time.Parse(time.RFC3339, strings.TrimSpace(until))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("pro-until: %w", err)
	}

	return normalized, t.UTC(), nil
}
