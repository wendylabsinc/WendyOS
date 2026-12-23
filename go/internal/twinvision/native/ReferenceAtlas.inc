// Included by SiteLocalization.cpp; the legacy SIFT map format stays unchanged.
namespace {
constexpr size_t atlasLimit=32*1024*1024;
size_t viewBytes(const ReferenceView&v){return 8+20*8+v.siftPoints.size()*131*4+v.orbPoints.size()*44;}
void captureReference(Map&m,const uint8_t*gray,int w,int h,const float*depth,const uint8_t*confidence,int dw,int dh,const double*k,const double*T){
 ReferenceView view;std::copy(k,k+4,view.k.begin());std::copy(T,T+16,view.transform.begin());
 cv::Mat image(h,w,CV_8U,const_cast<uint8_t*>(gray));
 auto lift=[&](const cv::KeyPoint&key,cv::Point3f&point){
  double x=key.pt.x,y=key.pt.y;int u=int(std::round(x*dw/w)),v=int(std::round(y*dh/h));
  if(u<1||v<1||u>=dw-1||v>=dh-1||confidence[v*dw+u]<2)return false;
  float z=depth[v*dw+u];if(!std::isfinite(z)||z<.25||z>6)return false;
  float minimum=z,maximum=z;
  for(int yy=v-1;yy<=v+1;++yy)for(int xx=u-1;xx<=u+1;++xx){float d=depth[yy*dw+xx];if(!std::isfinite(d))return false;minimum=std::min(minimum,d);maximum=std::max(maximum,d);}
  if(maximum-minimum>.05*z)return false;
  double cx=(x-k[2])*z/k[0],cy=(y-k[3])*z/k[1];
  point=cv::Point3f(T[0]*cx+T[4]*cy+T[8]*z+T[12],T[1]*cx+T[5]*cy+T[9]*z+T[13],T[2]*cx+T[6]*cy+T[10]*z+T[14]);
  return cv::checkRange(cv::Mat(point))&&cv::norm(point)<1000;
 };
 std::vector<cv::KeyPoint> keys;cv::Mat descriptors;
 cv::SIFT::create(3000)->detectAndCompute(image,cv::noArray(),keys,descriptors);
 for(size_t i=0;i<keys.size();++i){cv::Point3f p;if(lift(keys[i],p)){view.siftPoints.push_back(p);view.sift.push_back(descriptors.row(int(i)));}}
 keys.clear();cv::ORB::create(2000,1.2f,8,12,0,2,cv::ORB::HARRIS_SCORE,31,10)->detectAndCompute(image,cv::noArray(),keys,descriptors);
 for(size_t i=0;i<keys.size();++i){cv::Point3f p;if(lift(keys[i],p)){view.orbPoints.push_back(p);view.orb.push_back(descriptors.row(int(i)));}}
 if(view.siftPoints.empty()&&view.orbPoints.empty())return;
 m.referenceBytes+=viewBytes(view);m.views.push_back(std::move(view));
 while(m.views.size()>512||m.referenceBytes+8>atlasLimit){m.referenceBytes-=viewBytes(m.views.front());m.views.erase(m.views.begin());}
}
struct AtlasWriter {
 std::vector<uint8_t> bytes;
 void integer(uint64_t value,int count){for(int i=0;i<count;++i)bytes.push_back(uint8_t(value>>(8*i)));}
 void scalar(float value){uint32_t bits;std::memcpy(&bits,&value,4);integer(bits,4);}
 void scalar(double value){uint64_t bits;std::memcpy(&bits,&value,8);integer(bits,8);}
};
struct AtlasReader {
 const uint8_t*bytes;size_t size,at=0;
 uint64_t integer(int count){if(size-at<size_t(count))throw 1;uint64_t value=0;for(int i=0;i<count;++i)value|=uint64_t(bytes[at++])<<(8*i);return value;}
 float single(){uint32_t bits=uint32_t(integer(4));float v;std::memcpy(&v,&bits,4);if(!std::isfinite(v))throw 1;return v;}
 double real(){uint64_t bits=integer(8);double v;std::memcpy(&v,&bits,8);if(!std::isfinite(v))throw 1;return v;}
};
std::vector<uint8_t> serializeAtlas(const Map&m){
 AtlasWriter out;out.bytes.reserve(m.referenceBytes+8);out.integer(0x31415257,4);out.integer(m.views.size(),4); // WRA1
 for(const auto&v:m.views){
  out.integer(v.siftPoints.size(),4);out.integer(v.orbPoints.size(),4);
  for(auto x:v.k)out.scalar(x);for(auto x:v.transform)out.scalar(x);
  for(size_t i=0;i<v.siftPoints.size();++i){auto p=v.siftPoints[i];out.scalar(p.x);out.scalar(p.y);out.scalar(p.z);for(int c=0;c<128;++c)out.scalar(v.sift.at<float>(int(i),c));}
  for(size_t i=0;i<v.orbPoints.size();++i){auto p=v.orbPoints[i];out.scalar(p.x);out.scalar(p.y);out.scalar(p.z);for(int c=0;c<32;++c)out.integer(v.orb.at<uint8_t>(int(i),c),1);}
 }
 return out.bytes;
}
}
extern "C" int32_t WSMapReferenceAtlasSize(void*p){if(!p)return -1;auto&m=*static_cast<Map*>(p);return int32_t(m.referenceBytes+8);}
extern "C" int32_t WSMapExportReferenceAtlas(void*p,uint8_t*out,int32_t capacity){
 if(!p||!out||capacity<0)return -1;
 try{auto data=serializeAtlas(*static_cast<Map*>(p));if(data.size()>size_t(capacity))return -1;std::copy(data.begin(),data.end(),out);return int32_t(data.size());}catch(...){return -1;}
}
extern "C" int32_t WSMapImportReferenceAtlas(void*p,const uint8_t*data,int32_t size){
 if(!p||!data||size<8||size>int32_t(atlasLimit))return -1;
 try{
  AtlasReader in{data,size_t(size)};if(in.integer(4)!=0x31415257)return -1;auto count=in.integer(4);if(count>512)return -1;
  std::vector<ReferenceView> views;size_t total=0;
  for(size_t index=0;index<count;++index){
   auto ns=in.integer(4),no=in.integer(4);if(ns>3000||no>2000||ns+no==0||ns*524+no*44+160>in.size-in.at)return -1;
   ReferenceView v;for(auto&x:v.k)x=in.real();for(auto&x:v.transform)x=in.real();
   if(v.k[0]<1||v.k[1]<1||v.k[0]>100000||v.k[1]>100000||v.k[2]<0||v.k[3]<0||v.k[2]>8192||v.k[3]>8192)return -1;
   for(auto x:v.transform)if(std::abs(x)>1000)return -1;
   if(std::abs(v.transform[3])+std::abs(v.transform[7])+std::abs(v.transform[11])+std::abs(v.transform[15]-1)>1e-6)return -1;
   cv::Mat rotation(3,3,CV_64F);for(int c=0;c<3;++c)for(int r=0;r<3;++r)rotation.at<double>(r,c)=v.transform[4*c+r];
   if(cv::norm(rotation.t()*rotation-cv::Mat::eye(3,3,CV_64F))>1e-4||std::abs(cv::determinant(rotation)-1)>1e-4)return -1;
   auto point=[&](){float x=in.single(),y=in.single(),z=in.single();if(std::abs(x)>1000||std::abs(y)>1000||std::abs(z)>1000)throw 1;return cv::Point3f(x,y,z);};
   v.sift=cv::Mat(int(ns),128,CV_32F);for(int i=0;i<int(ns);++i){v.siftPoints.push_back(point());for(int c=0;c<128;++c){float f=in.single();if(f<0||f>512)return -1;v.sift.at<float>(i,c)=f;}}
   v.orb=cv::Mat(int(no),32,CV_8U);for(int i=0;i<int(no);++i){v.orbPoints.push_back(point());for(int c=0;c<32;++c)v.orb.at<uint8_t>(i,c)=uint8_t(in.integer(1));}
   total+=viewBytes(v);views.push_back(std::move(v));
  }
  if(in.at!=in.size)return -1;
  auto&m=*static_cast<Map*>(p);m.views=std::move(views);m.referenceBytes=total;return int32_t(count);
 }catch(...){return -1;}
}
