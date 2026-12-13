"""Looks into files: a gRPC service."""

import hashlib
import zipfile
from concurrent import futures
from io import BytesIO

import grpc

import inspector_pb2 as pb
import inspector_pb2_grpc as rpc


def look(name, b):
    """Returns the kind of a file and a few words about it."""
    if b.startswith(b"%PDF"):
        return "PDF", f"{b.count(b'/Type /Page') - b.count(b'/Type /Pages')} pages"
    if b.startswith(b"PAR1"):
        return "Parquet", "a table"
    if b.startswith(b"PK"):
        names = zipfile.ZipFile(BytesIO(b)).namelist()
        for part, kind in (("word/", "Word"), ("xl/", "Excel"), ("ppt/", "PowerPoint")):
            if any(n.startswith(part) for n in names):
                return kind, f"{len(names)} parts"
        return "ZIP", f"{len(names)} files"
    try:
        text = b.decode()
    except UnicodeDecodeError:
        return "Binary", ""
    return name.rpartition(".")[2].upper() or "Text", f"{len(text.splitlines())} lines"


class Inspector(rpc.InspectorServicer):
    def Inspect(self, request, context):
        try:
            kind, summary = look(request.name, request.content)
        except zipfile.BadZipFile:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "this archive is broken")
        return pb.Report(sha256=hashlib.sha256(request.content).hexdigest(), kind=kind, summary=summary)


if __name__ == "__main__":
    server = grpc.server(futures.ThreadPoolExecutor(8), options=[("grpc.max_receive_message_length", 32 << 20)])
    rpc.add_InspectorServicer_to_server(Inspector(), server)
    server.add_insecure_port("[::]:50051")
    server.start()
    print("listening on port 50051")
    server.wait_for_termination()
