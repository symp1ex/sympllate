package wordbatch

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"strings"
	"unicode/utf16"
)

const (
	bytesPerMiB      = 1 << 20
	maxDocBytes      = 64 * bytesPerMiB
	maxDocxBytes     = 128 * bytesPerMiB
	maxExpandedBytes = 512 * bytesPerMiB
	maxPartBytes     = 64 * bytesPerMiB
	maxStoryBytes    = 32 * bytesPerMiB
	maxMetadataBytes = 4 * bytesPerMiB
	maxPackageParts  = 4096
	maxXMLDepth      = 128

	packageRelationships  = "http://schemas.openxmlformats.org/package/2006/relationships"
	contentTypesNamespace = "http://schemas.openxmlformats.org/package/2006/content-types"
	officeRelationships   = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	strictRelationships   = "http://purl.oclc.org/ooxml/officeDocument/relationships"
	mainDocumentType      = "application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"
)

type relationship struct {
	ID     string `xml:"Id,attr"`
	Type   string `xml:"Type,attr"`
	Target string `xml:"Target,attr"`
	Mode   string `xml:"TargetMode,attr"`
}

func (r relationship) is(kind string) bool {
	return r.Type == officeRelationships+"/"+kind || r.Type == strictRelationships+"/"+kind
}

type documentPackage struct {
	entries map[string]*zip.File
	order   []*zip.File
	main    string
	size    int64
}

func readPackage(ctx context.Context, file *os.File) (*documentPackage, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("cannot read document file")
	}
	if info.Size() > maxDocxBytes {
		return nil, fmt.Errorf("DOCX exceeds the %d MiB file limit", maxDocxBytes/bytesPerMiB)
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil || len(reader.File) > maxPackageParts {
		return nil, errors.New("invalid DOCX archive or too many package parts")
	}
	pkg := &documentPackage{entries: make(map[string]*zip.File, len(reader.File)), order: reader.File}
	names := make(map[string]bool, len(reader.File))
	var total uint64
	for _, entry := range reader.File {
		name := strings.TrimSuffix(entry.Name, "/")
		key := strings.ToLower(name)
		if !validPartName(name) || names[key] || entry.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("invalid or duplicate DOCX part name")
		}
		names[key] = true
		if entry.UncompressedSize64 > maxPartBytes || total+entry.UncompressedSize64 > maxExpandedBytes {
			return nil, errors.New("DOCX exceeds the unpacked size limit")
		}
		total += entry.UncompressedSize64
		if !strings.HasSuffix(entry.Name, "/") {
			pkg.entries[entry.Name] = entry
		}
	}
	pkg.size = int64(total)

	rels, err := pkg.relationships(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, rel := range rels {
		if rel.is("officeDocument") {
			target, internal := rel.part("")
			if !internal || pkg.main != "" || pkg.entries[target] == nil {
				return nil, errors.New("invalid DOCX main document relationship")
			}
			pkg.main = target
		}
	}
	if pkg.main == "" {
		return nil, errors.New("DOCX has no main document")
	}
	if err := pkg.checkContentTypes(ctx); err != nil {
		return nil, err
	}
	return pkg, nil
}

func (p *documentPackage) checkContentTypes(ctx context.Context) error {
	data, err := p.readXML(ctx, "[Content_Types].xml", maxMetadataBytes)
	if err != nil {
		return err
	}
	main := false
	err = scanXML(ctx, data, "Types", func(start xml.StartElement, depth int) error {
		if start.Name.Space != contentTypesNamespace {
			return errors.New("invalid DOCX content types")
		}
		if depth != 2 {
			return nil
		}
		kind := attr(start, "", "ContentType")
		lower := strings.ToLower(kind)
		if strings.Contains(lower, "macroenabled") || strings.Contains(lower, "vbaproject") || strings.Contains(lower, "digital-signature") {
			return errors.New("macro-enabled and digitally signed packages are unsupported")
		}
		if start.Name.Local == "Override" && attr(start, "", "PartName") == "/"+p.main {
			main = kind == mainDocumentType
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !main {
		return errors.New("the package is not a supported DOCX document")
	}
	return nil
}

func (p *documentPackage) relationships(ctx context.Context, source string) ([]relationship, error) {
	name := "_rels/.rels"
	if source != "" {
		name = path.Join(path.Dir(source), "_rels", path.Base(source)+".rels")
		if p.entries[name] == nil {
			return nil, nil
		}
	}
	data, err := p.readXML(ctx, name, maxMetadataBytes)
	if err != nil {
		return nil, err
	}
	var rels []relationship
	ids := make(map[string]bool)
	err = scanXML(ctx, data, "Relationships", func(start xml.StartElement, depth int) error {
		if start.Name.Space != packageRelationships {
			return errors.New("invalid DOCX relationships")
		}
		if depth != 2 || start.Name.Local != "Relationship" {
			return nil
		}
		rel := relationship{ID: attr(start, "", "Id"), Type: attr(start, "", "Type"), Target: attr(start, "", "Target"), Mode: attr(start, "", "TargetMode")}
		if rel.ID == "" || ids[rel.ID] || len(rels) >= maxPackageParts {
			return errors.New("invalid or too many DOCX relationships")
		}
		ids[rel.ID] = true
		rels = append(rels, rel)
		return nil
	})
	return rels, err
}

func (r relationship) part(source string) (string, bool) {
	if r.Mode != "" && r.Mode != "Internal" {
		return "", false
	}
	target, err := url.Parse(r.Target)
	if err != nil || target.Scheme != "" || target.Host != "" || target.Fragment != "" || target.RawQuery != "" || target.Opaque != "" || target.Path == "" {
		return "", false
	}
	var name string
	if strings.HasPrefix(target.Path, "/") {
		name = path.Clean(strings.TrimPrefix(target.Path, "/"))
	} else {
		name = path.Join(path.Dir(source), target.Path)
	}
	return name, validPartName(name)
}

func validPartName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "../") &&
		!strings.HasPrefix(name, "/") && !strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

func (p *documentPackage) readXML(ctx context.Context, name string, limit uint64) ([]byte, error) {
	data, err := p.readPart(ctx, name, limit)
	if err != nil {
		return nil, err
	}
	return xmlUTF8(data, limit)
}

func (p *documentPackage) readPart(ctx context.Context, name string, limit uint64) ([]byte, error) {
	entry := p.entries[name]
	if entry == nil || entry.UncompressedSize64 > limit {
		return nil, errors.New("DOCX part is missing or exceeds its size limit")
	}
	var data bytes.Buffer
	if err := copyPart(ctx, &data, entry); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func copyPart(ctx context.Context, dst io.Writer, entry *zip.File) error {
	input, err := entry.Open()
	if err != nil {
		return errors.New("cannot unpack DOCX part")
	}
	defer input.Close()
	size := int64(entry.UncompressedSize64)
	read, err := io.Copy(dst, io.LimitReader(contextReader{ctx, input}, size+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || read != size {
		return errors.New("cannot read or write DOCX part")
	}
	return nil
}

func (p *documentPackage) write(ctx context.Context, file io.Writer, replacements map[string][]byte) error {
	writer := zip.NewWriter(file)
	var total uint64
	for _, entry := range p.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, changed := replacements[entry.Name]
		size := entry.UncompressedSize64
		if changed {
			size = uint64(len(data))
		}
		total += size
		if size > maxPartBytes || total > maxExpandedBytes {
			return errors.New("translated DOCX exceeds the unpacked size limit")
		}
		dst, err := writer.CreateHeader(&zip.FileHeader{Name: entry.Name, Method: entry.Method})
		if err != nil {
			return errors.New("cannot create translated DOCX part")
		}
		if changed {
			_, err = io.Copy(dst, contextReader{ctx, bytes.NewReader(data)})
		} else {
			err = copyPart(ctx, dst, entry)
		}
		if err != nil {
			return err
		}
	}
	return writer.Close()
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(data)
}

func xmlUTF8(data []byte, limit uint64) ([]byte, error) {
	if bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) {
		return data[3:], nil
	}
	if len(data) < 2 {
		return data, nil
	}
	little := bytes.HasPrefix(data, []byte{0xff, 0xfe})
	if !little && !bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		return data, nil
	}
	if len(data)%2 != 0 {
		return nil, errors.New("invalid UTF-16 DOCX part")
	}
	units := make([]uint16, (len(data)-2)/2)
	for i := range units {
		a, b := data[2+2*i], data[3+2*i]
		if little {
			a, b = b, a
		}
		units[i] = uint16(a)<<8 | uint16(b)
	}
	data = []byte(string(utf16.Decode(units)))
	if end := bytes.Index(data, []byte("?>")); bytes.HasPrefix(data, []byte("<?xml ")) && end >= 0 {
		// The rewritten part is UTF-8 and needs the matching declaration.
		data = append([]byte(`<?xml version="1.0" encoding="UTF-8"?>`), data[end+2:]...)
	}
	if uint64(len(data)) > limit {
		return nil, errors.New("decoded DOCX XML exceeds its size limit")
	}
	return data, nil
}

func scanXML(ctx context.Context, data []byte, root string, startElement func(xml.StartElement, int) error) error {
	decoder := xml.NewDecoder(contextReader{ctx, bytes.NewReader(data)})
	depth, roots := 0, 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if roots != 1 {
				return errors.New("missing DOCX XML root")
			}
			return nil
		}
		if err != nil {
			return errors.New("invalid DOCX XML")
		}
		switch value := token.(type) {
		case xml.Directive:
			return errors.New("XML directives are unsupported in DOCX parts")
		case xml.StartElement:
			depth++
			if depth == 1 {
				roots++
				if roots != 1 || value.Name.Local != root {
					return errors.New("unexpected DOCX XML root")
				}
			}
			if depth > maxXMLDepth {
				return errors.New("DOCX XML exceeds the nesting limit")
			}
			if err := startElement(value, depth); err != nil {
				return err
			}
		case xml.EndElement:
			depth--
		}
	}
}

func attr(start xml.StartElement, namespace, name string) string {
	for _, attr := range start.Attr {
		if attr.Name.Space == namespace && attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}
