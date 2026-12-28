package rdplink

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"time"
	"unsafe"

	"toolkit-proxy/internal/rdpenv"

	"golang.org/x/sys/windows"
)

const ALPN = "1c-toolkit/agent-1"
const serverName = "proxy.toolkit.invalid"

var ValidName = regexp.MustCompile("^[A-Za-z0-9_-]{1,48}$")
var ErrProfile = errors.New("invalid or uninitialized owner profile")

// Each side has its own identity. The public DER is the only item intended
// for transfer. Both owners must explicitly verify the other's fingerprint.
type Profile struct {
	Dir  string
	PC   bool
	Self tls.Certificate
}

func privateDir(path string) error {
	user, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return e
	}
	sid := user.User.Sid.String()
	sd, e := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if e != nil {
		return e
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return e
	}
	if e = windows.CreateDirectory(name, &sa); e != nil && !errors.Is(e, windows.ERROR_ALREADY_EXISTS) {
		return e
	}
	attrs, e := windows.GetFileAttributes(name)
	if e != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return ErrProfile
	}
	actual, e := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if e != nil || actual.String() != sd.String() {
		return ErrProfile
	}
	return nil
}
func ProfileDir(pc bool) (string, error) {
	dir, e := os.UserCacheDir()
	if e != nil || !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 {
		return "", ErrProfile
	}
	if pc {
		return filepath.Join(dir, "1C-MCP-Toolkit-RDP-PC"+rdpenv.Suffix), nil
	}
	return filepath.Join(dir, "1C-MCP-Toolkit-RDP-Agent"+rdpenv.Suffix), nil
}
func OpenProfile(pc, init bool) (*Profile, error) {
	dir, e := ProfileDir(pc)
	if e != nil {
		return nil, e
	}
	return openProfile(dir, pc, init)
}
func openProfile(dir string, pc, init bool) (*Profile, error) {
	if !init {
		if _, e := os.Lstat(dir); e != nil {
			return nil, ErrProfile
		}
	}
	if e := privateDir(dir); e != nil {
		return nil, e
	}
	p := &Profile{Dir: dir, PC: pc}
	name := filepath.Join(dir, "identity.pem")
	data, e := readSmall(name)
	if errors.Is(e, os.ErrNotExist) && init {
		data, e = createKey(pc)
		if e == nil {
			e = writeNew(name, data)
		}
	}
	if e != nil {
		return nil, ErrProfile
	}
	p.Self, e = tls.X509KeyPair(data, data)
	if e != nil || len(p.Self.Certificate) != 1 {
		return nil, ErrProfile
	}
	if _, e = validateDER(p.DER(), pc); e != nil {
		return nil, e
	}
	return p, nil
}
func readSmall(path string) ([]byte, error) {
	info, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || info.Size() > 16384 {
		return nil, ErrProfile
	}
	return os.ReadFile(path)
}
func writeNew(path string, b []byte) error {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = writeAll(f, b); e == nil {
		e = f.Sync()
	}
	return errors.Join(e, f.Close())
}
func createKey(pc bool) ([]byte, error) {
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return nil, e
	}
	sn, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if e != nil {
		return nil, e
	}
	now := time.Now()
	template := x509.Certificate{SerialNumber: sn, Subject: pkix.Name{CommonName: "Toolkit terminal"}, NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(2, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true}
	if pc {
		template.Subject.CommonName = serverName
		template.DNSNames = []string{serverName}
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	der, e := x509.CreateCertificate(rand.Reader, &template, &template, pub, priv)
	if e != nil {
		return nil, e
	}
	k, e := x509.MarshalPKCS8PrivateKey(priv)
	if e != nil {
		return nil, e
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k})...), nil
}
func validateDER(der []byte, pc bool) (*x509.Certificate, error) {
	cert, e := x509.ParseCertificate(der)
	usage := x509.ExtKeyUsageClientAuth
	if pc {
		usage = x509.ExtKeyUsageServerAuth
	}
	if e != nil || cert.IsCA || cert.PublicKeyAlgorithm != x509.Ed25519 || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != usage || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) || pc && cert.VerifyHostname(serverName) != nil || cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
		return nil, ErrDenied
	}
	return cert, nil
}
func (p *Profile) DER() []byte                 { return p.Self.Certificate[0] }
func Fingerprint(der []byte) string            { return fmt.Sprintf("%x", sha256.Sum256(der)) }
func (p *Profile) peerPath(name string) string { return filepath.Join(p.Dir, "peer-"+name+".json") }
func (p *Profile) validPeer(name string) bool {
	return ValidName.MatchString(name) && (p.PC || name == "pc")
}

type peerFile struct {
	Certificate []byte `json:"certificate"`
	Token       string `json:"token,omitempty"`
}

func (p *Profile) Trust(name, public, check string) error {
	if !p.validPeer(name) || len(public) > 4096 {
		return ErrDenied
	}
	der, e := base64.StdEncoding.DecodeString(public)
	if e != nil || Fingerprint(der) != check {
		return ErrDenied
	}
	if _, e := validateDER(der, !p.PC); e != nil {
		return e
	}
	pair := peerFile{Certificate: der}
	if p.PC {
		var token [32]byte
		rand.Read(token[:])
		pair.Token = hex.EncodeToString(token[:])
	}
	data, e := json.Marshal(pair)
	if e != nil {
		return e
	}
	return writeNew(p.peerPath(name), data)
}
func (p *Profile) Revoke(name string) error {
	if !p.validPeer(name) {
		return ErrDenied
	}
	// Drop only the peer, never outstanding intents or the owner's identity.
	return os.Remove(p.peerPath(name))
}

type Peer struct {
	profile     *Profile
	Name        string
	Fingerprint string
	Token       string
	cert        *x509.Certificate
}

func (p *Profile) Peer(name string) (*Peer, error) {
	if !p.validPeer(name) {
		return nil, ErrDenied
	}
	data, e := readSmall(p.peerPath(name))
	var saved peerFile
	if e != nil || Decode(data, &saved) != nil {
		return nil, ErrDenied
	}
	cert, e := validateDER(saved.Certificate, !p.PC)
	if e != nil || p.PC && len(saved.Token) != 64 {
		return nil, ErrDenied
	}
	return &Peer{p, name, Fingerprint(cert.Raw), saved.Token, cert}, nil
}
func (peer *Peer) Trusted() bool {
	if peer == nil {
		return false
	}
	now, e := peer.profile.Peer(peer.Name)
	return e == nil && now.Fingerprint == peer.Fingerprint && now.Token == peer.Token
}
func (peer *Peer) PairID() string {
	a, b := Fingerprint(peer.profile.DER()), peer.Fingerprint
	if !peer.profile.PC {
		a, b = b, a
	}
	return Fingerprint([]byte(a + b))
}
func (p *Profile) config(peers []*Peer) *tls.Config {
	pool := x509.NewCertPool()
	for _, peer := range peers {
		pool.AddCert(peer.cert)
	}
	return &tls.Config{Certificates: []tls.Certificate{p.Self}, NextProtos: []string{ALPN}, MinVersion: tls.VersionTLS13, SessionTicketsDisabled: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if s.NegotiatedProtocol != ALPN || len(s.PeerCertificates) != 1 {
				return ErrDenied
			}
			fp := Fingerprint(s.PeerCertificates[0].Raw)
			for _, peer := range peers {
				if peer.Fingerprint == fp && peer.Trusted() {
					return nil
				}
			}
			return ErrDenied
		}, RootCAs: pool, ClientCAs: pool}
}
func (p *Profile) AcceptTLS(ctx context.Context, c net.Conn, peers []*Peer) (net.Conn, *Peer, error) {
	if !p.PC || len(peers) == 0 {
		return nil, nil, ErrDenied
	}
	if e := c.SetDeadline(time.Now().Add(10 * time.Second)); e != nil {
		return nil, nil, e
	}
	cfg := p.config(peers)
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	secure := tls.Server(c, cfg)
	if secure.HandshakeContext(ctx) != nil {
		return nil, nil, ErrDenied
	}
	fp := Fingerprint(secure.ConnectionState().PeerCertificates[0].Raw)
	var selected *Peer
	for _, peer := range peers {
		if fp == peer.Fingerprint {
			if selected != nil {
				return nil, nil, ErrDenied
			}
			selected = peer
		}
	}
	if selected == nil {
		return nil, nil, ErrDenied
	}
	return secure, selected, nil
}
func (p *Profile) ConnectTLS(ctx context.Context, c net.Conn, pc *Peer) (net.Conn, error) {
	if p.PC || pc == nil || !pc.Trusted() {
		return nil, ErrDenied
	}
	if e := c.SetDeadline(time.Now().Add(10 * time.Second)); e != nil {
		return nil, e
	}
	if err := writeAll(c, []byte(Preface)); err != nil {
		return nil, err
	}
	cfg := p.config([]*Peer{pc})
	cfg.ServerName = serverName
	secure := tls.Client(c, cfg)
	if secure.HandshakeContext(ctx) != nil {
		return nil, ErrDenied
	}
	return secure, nil
}
