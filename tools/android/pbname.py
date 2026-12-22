# Prints the name and version of an apex_manifest.pb (fields 1 and 2).
import sys
b=open(sys.argv[1],'rb').read(); i=0; name=''; ver=0
def varint():
    global i
    n=0;s=0
    while True:
        c=b[i];i+=1;n|=(c&0x7f)<<s;s+=7
        if c<0x80: return n
while i<len(b):
    k=varint(); f,t=k>>3,k&7
    if t==2:
        n=varint()
        if f==1: name=b[i:i+n].decode()
        i+=n
    elif t==0:
        v=varint()
        if f==2: ver=v
    elif t==1: i+=8
    elif t==5: i+=4
    else: sys.exit('bad')
print(name, ver)
