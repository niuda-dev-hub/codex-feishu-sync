package main

import (
	"bytes"
	"context"
	"os/exec"
	"time"
)

// Read only document text. Do not unpack embedded objects, resolve links,
// invoke office programs or run macros. A separate resource-limited process
// bounds both decompression and PDF extraction.
const extractDocument = `
import io,sys,zipfile,xml.etree.ElementTree as ET
source=io.BytesIO(sys.stdin.buffer.read())
out=bytearray()
def add(s):
    out.extend(s.encode('utf-8'))
    if len(out)>131072:raise ValueError()
if source.getvalue().startswith(b'%PDF-'):
    from pypdf import PdfReader
    pdf=PdfReader(source)
    if pdf.is_encrypted or len(pdf.pages)>100:raise ValueError()
    for page in pdf.pages:add(page.extract_text()+'\n')
else:
    with zipfile.ZipFile(source) as doc:
        entry=doc.getinfo('word/document.xml')
        if entry.file_size>4194304:raise ValueError()
        data=doc.read(entry)
        if b'<!DOCTYPE' in data:raise ValueError()
        for node in ET.fromstring(data).iter():
            if node.tag.endswith('}t') and node.text:add(node.text)
            if node.tag.endswith('}p'):add('\n')
if not out.strip():raise ValueError()
sys.stdout.buffer.write(out)
`

func documentText(ctx context.Context, data []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "prlimit", "--as=402653184", "--cpu=5", "--", "python3", "-P", "-B", "-E", "-c", extractDocument)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Dir = "/"
	return cmd.Output()
}
