using System.Text;
using DocSharp.Binary.DocFileFormat;
using DocSharp.Binary.OpenXmlLib;
using DocSharp.Binary.OpenXmlLib.WordprocessingML;
using DocSharp.Binary.StructuredStorage.Reader;
using DocSharp.Binary.WordprocessingMLMapping;

if (args.Length != 2)
    return 2;

try
{
    using var input = File.OpenRead(args[0]);
    if (input.Length > 64L * 1024 * 1024)
        return 2;

    Encoding.RegisterProvider(CodePagesEncodingProvider.Instance);
    using var storage = new StructuredStorageReader(input);
    var source = new WordDocument(storage);
    using var file = new BoundedOutput(args[1]);
    using var output = WordprocessingDocument.Create(file, WordprocessingDocumentType.Document);
    Converter.Convert(source, output);
    return 0;
}
catch (Exception)
{
    // The parent reports the exit code without logging input or parser messages.
    Console.Error.WriteLine("DOC conversion failed.");
    return 1;
}

sealed class BoundedOutput(string path) : FileStream(path, FileMode.CreateNew, FileAccess.Write)
{
    private const long MaxBytes = 128L * 1024 * 1024;

    public override void Write(byte[] buffer, int offset, int count)
    {
        CheckSize(count);
        base.Write(buffer, offset, count);
    }

    public override void Write(ReadOnlySpan<byte> buffer)
    {
        CheckSize(buffer.Length);
        base.Write(buffer);
    }

    public override void WriteByte(byte value)
    {
        CheckSize(1);
        base.WriteByte(value);
    }

    private void CheckSize(int count)
    {
        if (Position > MaxBytes - count)
            throw new IOException("Converted DOCX exceeds the output limit.");
    }
}
