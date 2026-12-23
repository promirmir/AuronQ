package main
import (
 "os"
 "path/filepath"
 "testing"
 aq "auronq/internal/auronq"
)
func TestIsolatedBlockImport(t *testing.T) {
 dir:=t.TempDir()
 dest:=filepath.Join(dir,"blocks")
 var count int
 record:=func(step string,n,total int){if step=="copy"{count=n}}
 if err:=stageBlocks(filepath.Join(dir,"absent"),dest,record);err!=nil{t.Fatal(err)}
 for _,name:=range []string{"000000000000.json","000000000001.json","wallet.json","snapshot.json"}{
 if err:=os.WriteFile(filepath.Join(dir,name),[]byte("test"),0600);err!=nil{t.Fatal(err)}
 }
 if err:=stageBlocks(dir,dest,record);err!=nil{t.Fatal(err)}
 fs,err:=os.ReadDir(dest)
 if err!=nil||len(fs)!=2||count!=2{t.Fatal(fs,count,err)}
 if err:=os.Remove(filepath.Join(dir,"000000000000.json"));err!=nil{t.Fatal(err)}
 if err:=stageBlocks(dir,dest,record);err!=nil{t.Fatal(err)}
 if err:=stageBlocks(dir,filepath.Join(dir,"other"),record);err==nil{t.Fatal("gap not rejected")}
}
func TestStandaloneReplay(t *testing.T){
 dir:=t.TempDir()
 p:=filepath.Join(dir,"network.json")
 if err:=os.WriteFile(p,[]byte(testNetwork),0600);err!=nil{t.Fatal(err)}
 net,err:=aq.LoadNetwork(p)
 if err!=nil{t.Fatal(err)}
 if _,err:=aq.OpenChain(dir,net);err!=nil{t.Fatal(err)}
 var read,verified,saved bool
 _,err=aq.OpenChainWithProgress(dir,net,func(s string,n,total int){
 if s=="read"&&n==1&&total==1{read=true}
 if s=="verify"&&n==1&&total==1{verified=true}
 if s=="save"{saved=true}
 })
 if err!=nil||!read||!verified||!saved{t.Fatal(err,read,verified,saved)}
}

func TestDirectNoSeeds(t *testing.T){
 path:=filepath.Join(t.TempDir(),"network.json")
 if err:=os.WriteFile(path,[]byte(testNetwork),0600);err!=nil{t.Fatal(err)}
 n,err:=aq.LoadNetwork(path)
 if err!=nil{t.Fatal(err)}
 n.SeedPeers=[]string{"http://example.invalid:18444"}
 n.BootstrapManifests=[]string{"https://example.invalid/m"}
 n.DNSSeeds=[]string{"example.invalid"}
 d:=directConfig(n)
 if len(d.SeedPeers)+len(d.DNSSeeds)+len(d.BootstrapManifests)!=0 || d.NetworkID().String()!="44e62c2ace002a6660c14e252173c1aa303529c68e40c998e92da2b453f44f30b1e58c94d533587e2186004593fb856c433fcdb5418ed430ec8617e29529365c" {t.Fatal("unexpected direct config",d.NetworkID())}
}
